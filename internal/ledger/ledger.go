// Package ledger implements a double-entry payment ledger.
//
// Invariants:
//   - Every transaction's entries sum to zero (money is conserved).
//   - Amounts are integer minor units (cents); floats never touch money.
//   - Idempotency keys make retries safe: a key applies at most once.
//   - The journal is append-only; corrections are reversing entries.
//   - With a journal attached, mutations are write-ahead logged (fsynced)
//     before they are applied, so acknowledged state survives a crash.
//   - Holds (Day 5, holds.go) reserve against available balance
//     (posted minus active holds); capture posts a real balanced
//     transaction, release/expiry frees the reservation.
//   - Reversals (Day 6, reversals.go) refund a transaction as a new
//     reversing transaction linked to the original; cumulative
//     partial refunds never exceed what the original moved.
//   - Fees (Day 9, fees.go) charge a configurable rule on top of a
//     payment as its own explicit entry to a fee account — never a
//     hidden adjustment to the principal.
//   - FX (Day 10, fx.go) converts between currencies as two
//     balanced single-currency legs through FX clearing
//     accounts at an exact rational quote rate — never a
//     mixed-currency transaction, never a hidden spread.
package ledger

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/money"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

var (
	ErrUnbalanced       = errors.New("entries do not sum to zero")
	ErrUnknownAccount   = errors.New("unknown account")
	ErrAccountExists    = errors.New("account already exists")
	ErrCurrencyMismatch = errors.New("currency mismatch")
	ErrEmptyEntries     = errors.New("transaction has no entries")
	ErrZeroAmount       = errors.New("entry amount must be non-zero")
	ErrEmptyAccountID   = errors.New("account id is empty")
	ErrInvalidCurrency  = money.ErrInvalidCurrency
	// ErrEmptyIdempotencyKey: a mutation without a key cannot be made
	// exactly-once, so holds/captures refuse it rather than guess.
	ErrEmptyIdempotencyKey = errors.New("idempotency key is empty")
)

type Account struct {
	ID       string
	Currency string
}

type Entry struct {
	Account string `json:"account"`
	Amount  int64  `json:"amount"` // minor units; negative = debit out
}

type Transaction struct {
	ID             string
	IdempotencyKey string
	Currency       string
	Entries        []Entry
	CreatedAt      time.Time
}

// JournalWriter is the write-ahead log the ledger appends to before
// mutating in-memory state. *store.Journal satisfies it; tests substitute a
// failing writer to prove a journal error leaves state untouched.
type JournalWriter interface {
	Append(store.Record) error
}

// JournalStore is a journal that can also be replayed for recovery.
type JournalStore interface {
	JournalWriter
	Replay(func(store.Record) error) (store.ReplayResult, error)
	Truncate(validBytes int64) error
}

type Ledger struct {
	mu        sync.Mutex
	accounts  map[string]Account
	balances  map[string]int64
	journal   []Transaction
	byKey     map[string]string // idempotency key -> transaction ID
	seq       int
	holds     map[string]*Hold
	holdByKey map[string]string // reserve idempotency key -> hold ID
	holdSeq   int
	// Reversals (Day 6): the link records, indexed by ID, by client
	// idempotency key and by reversing transaction ID, plus the
	// cumulative refunded total per original transaction — the cap
	// partial refunds are checked against.
	reversals          map[string]*Reversal
	reversalByKey      map[string]string // client reversal key -> reversal ID
	reversalByTx       map[string]string // reversing transaction ID -> reversal ID
	refundedByOriginal map[string]int64  // original transaction ID -> refunded total
	reversalSeq        int
	// Fees (Day 9): the charge records, indexed by ID, by client
	// idempotency key and by the transaction that moved the money.
	fees     map[string]*FeeCharge
	feeByKey map[string]string // client fee key -> fee charge ID
	feeByTx  map[string]string // transaction ID -> fee charge ID
	feeSeq   int
	// FX (Day 10): conversion records, indexed by ID and by
	// client idempotency key.
	fxConversions map[string]*FXConversion
	fxByKey       map[string]string // client FX key -> conversion ID
	fxSeq         int
	// now is the clock hold expiry reads. A field (not a direct
	// time.Now call) so tests can move time without sleeping.
	now func() time.Time
	// wal is nil for a purely in-memory ledger (New). When set, every
	// mutation is appended (and fsynced by the store) before it is
	// applied, so acknowledged state is always recoverable by replay.
	wal JournalWriter
}

// New returns an in-memory ledger with no persistence.
func New() *Ledger {
	return &Ledger{
		accounts:           map[string]Account{},
		balances:           map[string]int64{},
		byKey:              map[string]string{},
		holds:              map[string]*Hold{},
		holdByKey:          map[string]string{},
		reversals:          map[string]*Reversal{},
		reversalByKey:      map[string]string{},
		reversalByTx:       map[string]string{},
		refundedByOriginal: map[string]int64{},
		fees:               map[string]*FeeCharge{},
		feeByKey:           map[string]string{},
		feeByTx:            map[string]string{},
		fxConversions:      map[string]*FXConversion{},
		fxByKey:            map[string]string{},
		now:                func() time.Time { return time.Now().UTC() },
	}
}

// NewWithJournal returns a ledger that write-ahead-logs every mutation to j.
// It starts empty: to rebuild state from an existing journal use Recover,
// which also replays. (Appending to a non-empty journal without replaying
// is refused by the store.)
func NewWithJournal(j JournalWriter) *Ledger {
	l := New()
	l.wal = j
	return l
}

// Recover rebuilds a ledger by replaying j from the beginning: accounts,
// balances, the transaction journal, the idempotency map and the ID
// sequence all come back exactly as they were. If the journal ends in a
// torn record (crash mid-write), that tail is truncated so new appends
// start from a clean offset; the returned result reports what happened.
func Recover(j JournalStore) (*Ledger, store.ReplayResult, error) {
	l := NewWithJournal(j)
	// l is not shared with anyone yet, so replay applies records without
	// taking the mutex — and, crucially, without re-appending them to the
	// journal they came from.
	res, err := j.Replay(l.applyRecovered)
	if err != nil {
		return nil, res, fmt.Errorf("recover ledger: %w", err)
	}
	if res.Truncated {
		if err := j.Truncate(res.ValidBytes); err != nil {
			return nil, res, fmt.Errorf("recover ledger: %w", err)
		}
	}
	return l, res, nil
}

// applyRecovered folds one journaled record back into memory, re-checking
// the invariants as it goes. A record that violates them means the journal
// is corrupt in a way the CRC did not catch, and recovery must fail loudly
// rather than rebuild wrong balances.
func (l *Ledger) applyRecovered(rec store.Record) error {
	switch rec.Type {
	case store.RecordAccountOpened:
		if rec.AccountID == "" {
			return ErrEmptyAccountID
		}
		if err := money.ValidateCurrency(rec.Currency); err != nil {
			return err
		}
		if _, ok := l.accounts[rec.AccountID]; ok {
			return fmt.Errorf("%w: %s", ErrAccountExists, rec.AccountID)
		}
		l.accounts[rec.AccountID] = Account{ID: rec.AccountID, Currency: rec.Currency}
		return nil

	case store.RecordTransactionPosted:
		if _, dup := l.byKey[rec.IdempotencyKey]; dup {
			return fmt.Errorf("duplicate idempotency key %q in journal", rec.IdempotencyKey)
		}
		if len(rec.Entries) == 0 {
			return ErrEmptyEntries
		}
		entries := make([]Entry, len(rec.Entries))
		var sum int64
		for i, e := range rec.Entries {
			if e.Amount == 0 {
				return ErrZeroAmount
			}
			acc, ok := l.accounts[e.Account]
			if !ok {
				return fmt.Errorf("%w: %s", ErrUnknownAccount, e.Account)
			}
			if acc.Currency != rec.Currency {
				return fmt.Errorf("%w: %s is %s", ErrCurrencyMismatch, e.Account, acc.Currency)
			}
			entries[i] = Entry{Account: e.Account, Amount: e.Amount}
			sum += e.Amount
		}
		if sum != 0 {
			return ErrUnbalanced
		}
		seq, err := parseTxSeq(rec.TxID)
		if err != nil {
			return err
		}
		for _, e := range entries {
			l.balances[e.Account] += e.Amount
		}
		l.journal = append(l.journal, Transaction{
			ID:             rec.TxID,
			IdempotencyKey: rec.IdempotencyKey,
			Currency:       rec.Currency,
			Entries:        entries,
			CreatedAt:      rec.Timestamp,
		})
		l.byKey[rec.IdempotencyKey] = rec.TxID
		if seq > l.seq {
			l.seq = seq
		}
		return nil

	case store.RecordHoldReserved, store.RecordHoldCaptured,
		store.RecordHoldReleased, store.RecordHoldExpired:
		return l.applyRecoveredHold(rec)

	case store.RecordTransactionReversed:
		return l.applyRecoveredReversal(rec)

	case store.RecordTransactionWithFee:
		return l.applyRecoveredFee(rec)

	case store.RecordTransactionWithFX:
		return l.applyRecoveredFX(rec)

	default:
		return fmt.Errorf("unknown journal record type %q", rec.Type)
	}
}

func parseTxSeq(txID string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(txID, "tx_"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("malformed transaction id %q in journal", txID)
	}
	return n, nil
}

func (l *Ledger) OpenAccount(id, currency string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if id == "" {
		return ErrEmptyAccountID
	}
	if err := money.ValidateCurrency(currency); err != nil {
		return err
	}
	if _, ok := l.accounts[id]; ok {
		return ErrAccountExists
	}
	// Write-ahead: the journal record hits disk before the account exists
	// in memory. If the append fails, nothing has changed and the caller
	// can retry safely.
	if l.wal != nil {
		rec := store.Record{
			Type:      store.RecordAccountOpened,
			AccountID: id,
			Currency:  currency,
			Timestamp: l.now(),
		}
		if err := l.wal.Append(rec); err != nil {
			return fmt.Errorf("journal account_opened: %w", err)
		}
	}
	l.accounts[id] = Account{ID: id, Currency: currency}
	return nil
}

// Post applies a balanced transaction exactly once per idempotency key.
// A duplicate key returns the original transaction ID with duplicate=true.
func (l *Ledger) Post(key, currency string, entries []Entry) (txID string, duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if id, ok := l.byKey[key]; ok {
		return id, true, nil
	}
	if len(entries) == 0 {
		return "", false, ErrEmptyEntries
	}
	var sum int64
	for _, e := range entries {
		if e.Amount == 0 {
			return "", false, ErrZeroAmount
		}
		acc, ok := l.accounts[e.Account]
		if !ok {
			return "", false, fmt.Errorf("%w: %s", ErrUnknownAccount, e.Account)
		}
		if acc.Currency != currency {
			return "", false, fmt.Errorf("%w: %s is %s", ErrCurrencyMismatch, e.Account, acc.Currency)
		}
		sum += e.Amount
	}
	if sum != 0 {
		return "", false, ErrUnbalanced
	}
	// Holds guard: a direct posting may overdraw an account with no
	// reservations (that is how external funding accounts work), but
	// it may not spend funds an active hold has reserved — otherwise
	// a capture could be honoured against money already gone. Due
	// holds expire first so they stop reserving. Capture itself does
	// not come through Post; it settles the hold in the same step.
	touched := map[string]bool{}
	for _, e := range entries {
		touched[e.Account] = true
	}
	if err := l.expireDueLocked(l.now(), touched); err != nil {
		return "", false, err
	}
	net := map[string]int64{}
	for _, e := range entries {
		net[e.Account] += e.Amount
	}
	for account, delta := range net {
		// held == 0 accounts keep Day 1 semantics (direct postings may
		// overdraw); the guard only protects reserved funds.
		if held := l.heldLocked(account); delta < 0 && held > 0 && l.balances[account]+delta < held {
			return "", false, fmt.Errorf(
				"%w: posting would spend funds reserved by active holds on %s",
				ErrInsufficientAvailable, account)
		}
	}
	tx := Transaction{
		ID:             fmt.Sprintf("tx_%06d", l.seq+1),
		IdempotencyKey: key,
		Currency:       currency,
		Entries:        append([]Entry(nil), entries...),
		CreatedAt:      l.now(),
	}
	// Write-ahead, same as OpenAccount: journal first, mutate second. A
	// failed append leaves balances, the idempotency map and the sequence
	// untouched, so the client can retry with the same key and get the
	// same transaction ID it would have had.
	if l.wal != nil {
		rec := store.Record{
			Type:           store.RecordTransactionPosted,
			TxID:           tx.ID,
			IdempotencyKey: key,
			Currency:       currency,
			Entries:        make([]store.Entry, len(entries)),
			Timestamp:      tx.CreatedAt,
		}
		for i, e := range entries {
			rec.Entries[i] = store.Entry{Account: e.Account, Amount: e.Amount}
		}
		if err := l.wal.Append(rec); err != nil {
			return "", false, fmt.Errorf("journal transaction_posted: %w", err)
		}
	}
	l.seq++
	for _, e := range entries {
		l.balances[e.Account] += e.Amount
	}
	l.journal = append(l.journal, tx)
	l.byKey[key] = tx.ID
	return tx.ID, false, nil
}

// Balance returns the posted balance: money that has actually moved.
// For what an account can still spend or reserve, see Balances
// (posted / held / available) in holds.go.
func (l *Ledger) Balance(account string) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.accounts[account]; !ok {
		return 0, ErrUnknownAccount
	}
	if err := l.expireDueLocked(l.now(), map[string]bool{account: true}); err != nil {
		return 0, err
	}
	return l.balances[account], nil
}

func (l *Ledger) JournalLen() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.journal)
}
