package ledger

// Holds / authorisations (Day 5): two-phase payments.
//
// Phase one, ReserveHold, earmarks funds on an account without moving
// them: the posted balance is unchanged, but the available balance
// (posted minus active holds) drops, so the same money cannot be
// promised twice. Phase two settles the hold exactly once:
//
//   - CaptureHold posts a real balanced transaction (source ->
//     destination) for all or part of the held amount. A partial
//     capture releases the remainder immediately — there is no
//     second capture against the same hold, which keeps the state
//     machine small enough to reason about and matches card
//     authorisations, where the uncaptured part falls away.
//   - ReleaseHold frees the reservation without moving money.
//   - Expiry frees it automatically once ExpiresAt passes. Expiry is
//     lazy: any operation touching the account first materialises
//     due holds as expired (journaled, like every transition), and
//     ExpireHolds sweeps everything. No background goroutine owns
//     state, so recovery and tests stay deterministic.
//
// A hold names its destination at reserve time (like a card auth
// names the merchant), so capture cannot be redirected to a different
// payee than the one the funds were reserved for.
//
// Idempotency: reserve and capture each take a client key. Retrying
// a reserve with the same key returns the original hold; retrying a
// capture with the same key returns the original capture transaction.
// Capturing with a different key, or capturing/releasing a hold that
// already settled the other way, is ErrHoldNotActive — a conflict
// the caller must look at, not a silent no-op. Releasing an already
// released hold is the one exception: it returns duplicate=true,
// because "make sure this is not held" is safely repeatable.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// HoldState is where a hold is in its lifecycle. active is the only
// non-terminal state; every hold settles exactly once.
type HoldState string

const (
	HoldActive   HoldState = "active"
	HoldCaptured HoldState = "captured"
	HoldReleased HoldState = "released"
	HoldExpired  HoldState = "expired"
)

var (
	// ErrUnknownHold: no hold with that ID (never existed here).
	ErrUnknownHold = errors.New("unknown hold")
	// ErrHoldNotActive: the hold already settled (captured, released
	// or expired) and this transition conflicts with that outcome.
	ErrHoldNotActive = errors.New("hold is not active")
	// ErrInsufficientAvailable: the account's available balance
	// (posted minus active holds) cannot cover the reservation, or a
	// direct posting tried to spend reserved funds.
	ErrInsufficientAvailable = errors.New("insufficient available balance")
	// ErrInvalidHoldAmount: hold/capture amounts must be positive
	// minor units (capture 0 means "capture the full hold").
	ErrInvalidHoldAmount = errors.New("hold amount must be positive")
	// ErrCaptureExceedsHold: capturing more than was reserved would
	// spend money nobody authorised.
	ErrCaptureExceedsHold = errors.New("capture amount exceeds held amount")
	// ErrHoldSameAccount: reserving from an account to itself moves
	// nothing and only confuses available-balance maths.
	ErrHoldSameAccount = errors.New("hold destination is the source account")
	// ErrHoldExpiryInPast: an expiry that has already passed would
	// create a hold that is dead on arrival.
	ErrHoldExpiryInPast = errors.New("hold expiry is in the past")
	// ErrCaptureKeyReused: a capture key already settled a different
	// hold. Keys identify one capture, not a batch of them.
	ErrCaptureKeyReused = errors.New("capture idempotency key already used for another hold")
)

// Hold is one authorisation. Amount is what was reserved;
// CapturedAmount is what capture actually moved (<= Amount, the
// remainder was released). CaptureTxID links to the balanced
// transaction capture posted, so the money movement is auditable in
// the same journal as every other posting.
type Hold struct {
	ID             string
	AccountID      string // funds reserved from here
	DestinationID  string // capture pays here
	Amount         int64  // minor units reserved
	CapturedAmount int64  // minor units captured (0 until captured)
	Currency       string
	State          HoldState
	IdempotencyKey string // reserve key
	CaptureKey     string // capture key, once captured
	CaptureTxID    string // capture transaction, once captured
	CreatedAt      time.Time
	ExpiresAt      *time.Time // nil = no expiry
	SettledAt      *time.Time // capture/release/expiry time
}

// ReserveHoldRequest is a phase-one authorisation. Currency is not
// a field: it is derived from the source account (and the
// destination must match), so a request can never disagree with the
// accounts it touches.
type ReserveHoldRequest struct {
	IdempotencyKey string
	AccountID      string
	DestinationID  string
	Amount         int64 // minor units, must be > 0
	ExpiresAt      *time.Time
}

// AccountBalances is the three numbers a payment account has once
// holds exist. Available = Posted - Held is what can be reserved or
// spent; Posted alone overstates it whenever a hold is active.
type AccountBalances struct {
	Account   string
	Currency  string
	Posted    int64
	Held      int64
	Available int64
}

// CaptureTxKey namespaces a capture's transaction idempotency key by
// hold, so it can never collide with a client posting key or with
// another hold's capture in the shared byKey map / transactions
// table. The client's capture key lives on the hold itself.
func CaptureTxKey(holdID string) string { return "hold_capture:" + holdID }

// ReserveHold earmarks req.Amount on the source account. It fails
// with ErrInsufficientAvailable if available balance cannot cover
// it. A retry with the same idempotency key returns the original
// hold with duplicate=true, whatever state it has since reached.
func (l *Ledger) ReserveHold(req ReserveHoldRequest) (hold Hold, duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if req.IdempotencyKey == "" {
		return Hold{}, false, ErrEmptyIdempotencyKey
	}
	now := l.now()
	if id, ok := l.holdByKey[req.IdempotencyKey]; ok {
		h := l.holds[id]
		if err := l.expireDueLocked(now, map[string]bool{h.AccountID: true}); err != nil {
			return Hold{}, false, err
		}
		return *h, true, nil
	}
	if req.Amount <= 0 {
		return Hold{}, false, ErrInvalidHoldAmount
	}
	if req.AccountID == "" || req.DestinationID == "" {
		return Hold{}, false, ErrEmptyAccountID
	}
	if req.AccountID == req.DestinationID {
		return Hold{}, false, ErrHoldSameAccount
	}
	src, ok := l.accounts[req.AccountID]
	if !ok {
		return Hold{}, false, fmt.Errorf("%w: %s", ErrUnknownAccount, req.AccountID)
	}
	dst, ok := l.accounts[req.DestinationID]
	if !ok {
		return Hold{}, false, fmt.Errorf("%w: %s", ErrUnknownAccount, req.DestinationID)
	}
	if dst.Currency != src.Currency {
		return Hold{}, false, fmt.Errorf("%w: %s is %s, %s is %s",
			ErrCurrencyMismatch, req.AccountID, src.Currency, req.DestinationID, dst.Currency)
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(now) {
		return Hold{}, false, ErrHoldExpiryInPast
	}
	if err := l.expireDueLocked(now, map[string]bool{req.AccountID: true}); err != nil {
		return Hold{}, false, err
	}
	if available := l.balances[req.AccountID] - l.heldLocked(req.AccountID); req.Amount > available {
		return Hold{}, false, fmt.Errorf("%w: %s has %d available, hold needs %d",
			ErrInsufficientAvailable, req.AccountID, available, req.Amount)
	}
	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		v := *req.ExpiresAt
		expiresAt = &v
	}
	h := &Hold{
		ID:             fmt.Sprintf("hold_%06d", l.holdSeq+1),
		AccountID:      req.AccountID,
		DestinationID:  req.DestinationID,
		Amount:         req.Amount,
		Currency:       src.Currency,
		State:          HoldActive,
		IdempotencyKey: req.IdempotencyKey,
		CreatedAt:      now,
		ExpiresAt:      expiresAt,
	}
	if l.wal != nil {
		rec := store.Record{
			Type:           store.RecordHoldReserved,
			HoldID:         h.ID,
			AccountID:      h.AccountID,
			DestinationID:  h.DestinationID,
			IdempotencyKey: h.IdempotencyKey,
			Currency:       h.Currency,
			Amount:         h.Amount,
			ExpiresAt:      h.ExpiresAt,
			Timestamp:      now,
		}
		if err := l.wal.Append(rec); err != nil {
			return Hold{}, false, fmt.Errorf("journal hold_reserved: %w", err)
		}
	}
	l.holdSeq++
	l.holds[h.ID] = h
	l.holdByKey[h.IdempotencyKey] = h.ID
	return *h, false, nil
}

// CaptureHold settles an active hold by posting a balanced
// transaction source -> destination. amount == 0 captures the full
// held amount; a smaller amount is a partial capture and releases
// the remainder. Retrying with the same capture key returns the
// original transaction with duplicate=true; any other attempt to
// capture a settled hold is ErrHoldNotActive.
func (l *Ledger) CaptureHold(holdID, captureKey string, amount int64) (hold Hold, txID string, duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if captureKey == "" {
		return Hold{}, "", false, ErrEmptyIdempotencyKey
	}
	h, ok := l.holds[holdID]
	if !ok {
		return Hold{}, "", false, fmt.Errorf("%w: %s", ErrUnknownHold, holdID)
	}
	now := l.now()
	if err := l.expireDueLocked(now, map[string]bool{h.AccountID: true}); err != nil {
		return Hold{}, "", false, err
	}
	if h.State == HoldCaptured && h.CaptureKey == captureKey {
		return *h, h.CaptureTxID, true, nil
	}
	for _, other := range l.holds {
		if other.ID != holdID && other.CaptureKey == captureKey && captureKey != "" {
			return Hold{}, "", false, fmt.Errorf("%w: %s", ErrCaptureKeyReused, other.ID)
		}
	}
	if h.State != HoldActive {
		return *h, "", false, fmt.Errorf("%w: %s is %s", ErrHoldNotActive, holdID, h.State)
	}
	if amount < 0 {
		return Hold{}, "", false, ErrInvalidHoldAmount
	}
	if amount == 0 {
		amount = h.Amount
	}
	if amount > h.Amount {
		return Hold{}, "", false, fmt.Errorf("%w: hold %s reserved %d, capture asked %d",
			ErrCaptureExceedsHold, holdID, h.Amount, amount)
	}
	entries := []Entry{
		{Account: h.AccountID, Amount: -amount},
		{Account: h.DestinationID, Amount: amount},
	}
	tx := Transaction{
		ID:             fmt.Sprintf("tx_%06d", l.seq+1),
		IdempotencyKey: CaptureTxKey(h.ID),
		Currency:       h.Currency,
		Entries:        entries,
		CreatedAt:      now,
	}
	// One journal record for transition + money movement: recovery
	// either sees both or neither, never a captured hold whose
	// transaction vanished (or the reverse).
	if l.wal != nil {
		rec := store.Record{
			Type:           store.RecordHoldCaptured,
			HoldID:         h.ID,
			AccountID:      h.AccountID,
			DestinationID:  h.DestinationID,
			TxID:           tx.ID,
			IdempotencyKey: captureKey,
			Currency:       h.Currency,
			Amount:         amount,
			Entries: []store.Entry{
				{Account: h.AccountID, Amount: -amount},
				{Account: h.DestinationID, Amount: amount},
			},
			Timestamp: now,
		}
		if err := l.wal.Append(rec); err != nil {
			return Hold{}, "", false, fmt.Errorf("journal hold_captured: %w", err)
		}
	}
	l.seq++
	for _, e := range entries {
		l.balances[e.Account] += e.Amount
	}
	l.journal = append(l.journal, tx)
	l.byKey[tx.IdempotencyKey] = tx.ID
	h.State = HoldCaptured
	h.CapturedAmount = amount
	h.CaptureKey = captureKey
	h.CaptureTxID = tx.ID
	h.SettledAt = &now
	return *h, tx.ID, false, nil
}

// ReleaseHold frees an active hold without moving money. Releasing
// an already released hold returns duplicate=true; releasing a
// captured or expired hold is ErrHoldNotActive.
func (l *Ledger) ReleaseHold(holdID string) (hold Hold, duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.holds[holdID]
	if !ok {
		return Hold{}, false, fmt.Errorf("%w: %s", ErrUnknownHold, holdID)
	}
	now := l.now()
	if err := l.expireDueLocked(now, map[string]bool{h.AccountID: true}); err != nil {
		return Hold{}, false, err
	}
	if h.State == HoldReleased {
		return *h, true, nil
	}
	if h.State != HoldActive {
		return *h, false, fmt.Errorf("%w: %s is %s", ErrHoldNotActive, holdID, h.State)
	}
	if l.wal != nil {
		rec := store.Record{
			Type:          store.RecordHoldReleased,
			HoldID:        h.ID,
			AccountID:     h.AccountID,
			DestinationID: h.DestinationID,
			Currency:      h.Currency,
			Amount:        h.Amount,
			Timestamp:     now,
		}
		if err := l.wal.Append(rec); err != nil {
			return Hold{}, false, fmt.Errorf("journal hold_released: %w", err)
		}
	}
	h.State = HoldReleased
	h.SettledAt = &now
	return *h, false, nil
}

// GetHold returns one hold, materialising its expiry first if due.
func (l *Ledger) GetHold(holdID string) (Hold, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.holds[holdID]
	if !ok {
		return Hold{}, fmt.Errorf("%w: %s", ErrUnknownHold, holdID)
	}
	if err := l.expireDueLocked(l.now(), map[string]bool{h.AccountID: true}); err != nil {
		return Hold{}, err
	}
	return *h, nil
}

// Balances returns posted / held / available for one account,
// expiring due holds first so Held never counts dead reservations.
func (l *Ledger) Balances(account string) (AccountBalances, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	acc, ok := l.accounts[account]
	if !ok {
		return AccountBalances{}, fmt.Errorf("%w: %s", ErrUnknownAccount, account)
	}
	if err := l.expireDueLocked(l.now(), map[string]bool{account: true}); err != nil {
		return AccountBalances{}, err
	}
	posted := l.balances[account]
	held := l.heldLocked(account)
	return AccountBalances{
		Account: account, Currency: acc.Currency,
		Posted: posted, Held: held, Available: posted - held,
	}, nil
}

// ExpireHolds materialises every due active hold as expired and
// returns how many settled that way. Lazy expiry on touch already
// keeps balances correct; this sweep exists for operators and for
// consumers that want the state (and journal record) promptly
// rather than whenever the account is next touched.
func (l *Ledger) ExpireHolds() (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	before := 0
	for _, h := range l.holds {
		if h.State == HoldExpired {
			before++
		}
	}
	if err := l.expireDueLocked(l.now(), nil); err != nil {
		return 0, err
	}
	after := 0
	for _, h := range l.holds {
		if h.State == HoldExpired {
			after++
		}
	}
	return after - before, nil
}

// heldLocked sums active holds on account. Callers expire due holds
// first; anything still active here genuinely reserves funds.
func (l *Ledger) heldLocked(account string) int64 {
	var held int64
	for _, h := range l.holds {
		if h.AccountID == account && h.State == HoldActive {
			held += h.Amount
		}
	}
	return held
}

// expireDueLocked transitions active holds whose expiry has passed
// (all accounts when accounts is nil, else only those accounts),
// journaling each transition before applying it. Caller holds mu.
func (l *Ledger) expireDueLocked(now time.Time, accounts map[string]bool) error {
	for _, h := range l.holds {
		if h.State != HoldActive || h.ExpiresAt == nil || h.ExpiresAt.After(now) {
			continue
		}
		if accounts != nil && !accounts[h.AccountID] {
			continue
		}
		if l.wal != nil {
			rec := store.Record{
				Type:          store.RecordHoldExpired,
				HoldID:        h.ID,
				AccountID:     h.AccountID,
				DestinationID: h.DestinationID,
				Currency:      h.Currency,
				Amount:        h.Amount,
				Timestamp:     now,
			}
			if err := l.wal.Append(rec); err != nil {
				return fmt.Errorf("journal hold_expired: %w", err)
			}
		}
		h.State = HoldExpired
		settled := now
		h.SettledAt = &settled
	}
	return nil
}

// applyRecoveredHold folds one hold record back into memory during
// recovery, re-checking the lifecycle invariants. The record's own
// timestamp is "now" for expiry purposes, so replay is deterministic
// regardless of when recovery runs.
func (l *Ledger) applyRecoveredHold(rec store.Record) error {
	switch rec.Type {
	case store.RecordHoldReserved:
		if rec.HoldID == "" || rec.IdempotencyKey == "" {
			return errors.New("hold_reserved record missing hold id or idempotency key")
		}
		if _, dup := l.holds[rec.HoldID]; dup {
			return fmt.Errorf("duplicate hold %q in journal", rec.HoldID)
		}
		if _, dup := l.holdByKey[rec.IdempotencyKey]; dup {
			return fmt.Errorf("duplicate hold idempotency key %q in journal", rec.IdempotencyKey)
		}
		src, ok := l.accounts[rec.AccountID]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownAccount, rec.AccountID)
		}
		dst, ok := l.accounts[rec.DestinationID]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownAccount, rec.DestinationID)
		}
		if src.Currency != rec.Currency || dst.Currency != rec.Currency {
			return fmt.Errorf("%w: hold %s is %s", ErrCurrencyMismatch, rec.HoldID, rec.Currency)
		}
		if rec.Amount <= 0 {
			return ErrInvalidHoldAmount
		}
		if rec.AccountID == rec.DestinationID {
			return ErrHoldSameAccount
		}
		// Available check as of the record's timestamp: holds that
		// had already expired by then did not reserve funds, even
		// if their expiry record comes later in the journal (lazy
		// expiry materialises on touch, possibly after this reserve
		// was acknowledged... in live operation expiry is journaled
		// before the reserve that depends on it, so this is defence
		// in depth, computed the same way).
		var held int64
		for _, h := range l.holds {
			if h.AccountID == rec.AccountID && h.State == HoldActive &&
				(h.ExpiresAt == nil || h.ExpiresAt.After(rec.Timestamp)) {
				held += h.Amount
			}
		}
		if rec.Amount > l.balances[rec.AccountID]-held {
			return fmt.Errorf("%w: hold %s in journal exceeds available balance",
				ErrInsufficientAvailable, rec.HoldID)
		}
		seq, err := parseHoldSeq(rec.HoldID)
		if err != nil {
			return err
		}
		l.holds[rec.HoldID] = &Hold{
			ID: rec.HoldID, AccountID: rec.AccountID,
			DestinationID: rec.DestinationID, Amount: rec.Amount,
			Currency: rec.Currency, State: HoldActive,
			IdempotencyKey: rec.IdempotencyKey,
			CreatedAt:      rec.Timestamp, ExpiresAt: rec.ExpiresAt,
		}
		l.holdByKey[rec.IdempotencyKey] = rec.HoldID
		if seq > l.holdSeq {
			l.holdSeq = seq
		}
		return nil

	case store.RecordHoldCaptured:
		h, ok := l.holds[rec.HoldID]
		if !ok {
			return fmt.Errorf("%w: %s in journal", ErrUnknownHold, rec.HoldID)
		}
		if h.State != HoldActive {
			return fmt.Errorf("%w: capture of %s hold %s in journal", ErrHoldNotActive, h.State, rec.HoldID)
		}
		if rec.Amount <= 0 || rec.Amount > h.Amount {
			return fmt.Errorf("%w: hold %s captured %d of %d in journal",
				ErrCaptureExceedsHold, rec.HoldID, rec.Amount, h.Amount)
		}
		if len(rec.Entries) != 2 ||
			rec.Entries[0].Account != h.AccountID || rec.Entries[0].Amount != -rec.Amount ||
			rec.Entries[1].Account != h.DestinationID || rec.Entries[1].Amount != rec.Amount {
			return fmt.Errorf("hold_captured record for %s does not match the hold", rec.HoldID)
		}
		seq, err := parseTxSeq(rec.TxID)
		if err != nil {
			return err
		}
		entries := []Entry{
			{Account: h.AccountID, Amount: -rec.Amount},
			{Account: h.DestinationID, Amount: rec.Amount},
		}
		for _, e := range entries {
			l.balances[e.Account] += e.Amount
		}
		l.journal = append(l.journal, Transaction{
			ID: rec.TxID, IdempotencyKey: CaptureTxKey(h.ID),
			Currency: h.Currency, Entries: entries, CreatedAt: rec.Timestamp,
		})
		l.byKey[CaptureTxKey(h.ID)] = rec.TxID
		if seq > l.seq {
			l.seq = seq
		}
		h.State = HoldCaptured
		h.CapturedAmount = rec.Amount
		h.CaptureKey = rec.IdempotencyKey
		h.CaptureTxID = rec.TxID
		settled := rec.Timestamp
		h.SettledAt = &settled
		return nil

	case store.RecordHoldReleased, store.RecordHoldExpired:
		h, ok := l.holds[rec.HoldID]
		if !ok {
			return fmt.Errorf("%w: %s in journal", ErrUnknownHold, rec.HoldID)
		}
		if h.State != HoldActive {
			return fmt.Errorf("%w: %s of %s hold %s in journal",
				ErrHoldNotActive, rec.Type, h.State, rec.HoldID)
		}
		if rec.Type == store.RecordHoldReleased {
			h.State = HoldReleased
		} else {
			h.State = HoldExpired
		}
		settled := rec.Timestamp
		h.SettledAt = &settled
		return nil
	}
	return fmt.Errorf("unknown journal record type %q", rec.Type)
}

func parseHoldSeq(holdID string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(holdID, "hold_"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("malformed hold id %q in journal", holdID)
	}
	return n, nil
}
