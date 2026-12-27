package pgstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// ImportTarget is what journal import writes into. *Store satisfies
// it; tests substitute a fake so import logic is verified without a
// live Postgres.
type ImportTarget interface {
	EnsureAccount(ctx context.Context, id, currency string) (created bool, err error)
	PostImported(ctx context.Context, id, key, currency string, entries []ledger.Entry, createdAt time.Time) (txID string, duplicate bool, err error)
	// Hold import (Day 5): preserve hold IDs, capture transaction
	// IDs and timestamps; emit no outbox events.
	ReserveHoldImported(ctx context.Context, h ledger.Hold) (duplicate bool, err error)
	CaptureHoldImported(ctx context.Context, holdID, captureKey, txID string, amount int64, at time.Time) (duplicate bool, err error)
	SettleHoldImported(ctx context.Context, holdID string, state ledger.HoldState, at time.Time) (duplicate bool, err error)
	// Reversal import (Day 6): preserve reversal and reversing
	// transaction IDs and timestamps; emit no outbox events.
	ReverseTransactionImported(ctx context.Context, r ledger.Reversal) (duplicate bool, err error)
}

// Compile-time proof the real store can be an import target.
var _ ImportTarget = (*Store)(nil)

// ImportReport counts what an import (or dry run) saw and did.
type ImportReport struct {
	Records           int  // valid journal records read
	AccountsPlanned   int  // account_opened records in the journal
	AccountsCreated   int  // actually created (0 on dry run / re-import)
	AccountsExisting  int  // already present with matching currency
	TransactionsSeen  int  // transaction_posted records in the journal
	TransactionsAdded int  // actually inserted
	TransactionsDup   int  // already present by idempotency key
	HoldsPlanned      int  // hold_reserved records in the journal
	HoldsAdded        int  // actually inserted
	HoldsDup          int  // already present by reserve key
	HoldSettlements   int  // capture/release/expire records seen
	ReversalsPlanned  int  // transaction_reversed records in the journal
	ReversalsAdded    int  // actually inserted
	ReversalsDup      int  // already present by reversal idempotency key
	TruncatedTail     bool // journal ended in a torn/corrupt record
	DryRun            bool
}

// ImportOptions controls ImportJournal.
type ImportOptions struct {
	// DryRun validates and counts without writing anything; the
	// target may be nil in that mode. This is the mode to run first
	// against a production journal.
	DryRun bool
}

// PlanImport validates a journal's records as a sequence — accounts
// opened before use, currencies consistent, entries balanced,
// idempotency keys unique within the journal — and counts them. It
// mirrors ledger recovery's checks: a journal that would not recover
// into memory must not be imported into Postgres either.
func PlanImport(records []store.Record) (ImportReport, error) {
	var rep ImportReport
	accounts := map[string]string{} // id -> currency
	keys := map[string]bool{}
	balances := map[string]int64{}
	type plannedHold struct {
		account, destination, currency string
		amount                         int64
		state                          ledger.HoldState
		expiresAt                      *time.Time
	}
	holds := map[string]*plannedHold{}
	holdKeys := map[string]bool{}
	captureKeys := map[string]bool{}
	// Transactions as the journal builds them, for reversal
	// validation: a reversal must name an earlier transaction, must
	// not reverse a reversal, and its entries must be exactly the
	// reversing entries the rules produce at that point.
	type plannedTx struct {
		currency   string
		entries    []ledger.Entry
		isReversal bool
	}
	transactions := map[string]*plannedTx{}
	refunded := map[string]int64{} // original tx id -> cumulative refunded
	reversalIDs := map[string]bool{}
	reversalKeys := map[string]bool{}
	for i, rec := range records {
		rep.Records++
		switch rec.Type {
		case store.RecordAccountOpened:
			if err := ValidateAccount(rec.AccountID, rec.Currency); err != nil {
				return rep, fmt.Errorf("journal record %d: %w", i+1, err)
			}
			if existing, ok := accounts[rec.AccountID]; ok && existing != rec.Currency {
				return rep, fmt.Errorf("journal record %d: %w: %s opened as both %s and %s",
					i+1, ledger.ErrCurrencyMismatch, rec.AccountID, existing, rec.Currency)
			}
			accounts[rec.AccountID] = rec.Currency
			rep.AccountsPlanned++

		case store.RecordTransactionPosted:
			entries := make([]ledger.Entry, len(rec.Entries))
			for j, e := range rec.Entries {
				entries[j] = ledger.Entry{Account: e.Account, Amount: e.Amount}
			}
			if err := ValidatePost(rec.IdempotencyKey, rec.Currency, entries); err != nil {
				return rep, fmt.Errorf("journal record %d (%s): %w", i+1, rec.TxID, err)
			}
			if keys[rec.IdempotencyKey] {
				return rep, fmt.Errorf("journal record %d: duplicate idempotency key %q in journal",
					i+1, rec.IdempotencyKey)
			}
			keys[rec.IdempotencyKey] = true
			if transactions[rec.TxID] != nil {
				return rep, fmt.Errorf("journal record %d: duplicate transaction id %q in journal", i+1, rec.TxID)
			}
			transactions[rec.TxID] = &plannedTx{currency: rec.Currency, entries: entries}
			for _, e := range entries {
				balances[e.Account] += e.Amount
			}
			for _, e := range entries {
				currency, ok := accounts[e.Account]
				if !ok {
					return rep, fmt.Errorf("journal record %d (%s): %w: %s (not opened earlier in journal)",
						i+1, rec.TxID, ledger.ErrUnknownAccount, e.Account)
				}
				if currency != rec.Currency {
					return rep, fmt.Errorf("journal record %d (%s): %w: %s is %s",
						i+1, rec.TxID, ledger.ErrCurrencyMismatch, e.Account, currency)
				}
			}
			rep.TransactionsSeen++

		case store.RecordHoldReserved:
			if rec.HoldID == "" || rec.IdempotencyKey == "" {
				return rep, fmt.Errorf("journal record %d: hold_reserved missing hold id or key", i+1)
			}
			if holds[rec.HoldID] != nil || holdKeys[rec.IdempotencyKey] {
				return rep, fmt.Errorf("journal record %d: duplicate hold or reserve key %q in journal", i+1, rec.IdempotencyKey)
			}
			src, ok := accounts[rec.AccountID]
			if !ok {
				return rep, fmt.Errorf("journal record %d: %w: %s (not opened earlier in journal)", i+1, ledger.ErrUnknownAccount, rec.AccountID)
			}
			dst, ok := accounts[rec.DestinationID]
			if !ok {
				return rep, fmt.Errorf("journal record %d: %w: %s (not opened earlier in journal)", i+1, ledger.ErrUnknownAccount, rec.DestinationID)
			}
			if src != rec.Currency || dst != rec.Currency {
				return rep, fmt.Errorf("journal record %d: %w: hold %s is %s", i+1, ledger.ErrCurrencyMismatch, rec.HoldID, rec.Currency)
			}
			if rec.Amount <= 0 {
				return rep, fmt.Errorf("journal record %d: %w", i+1, ledger.ErrInvalidHoldAmount)
			}
			if rec.AccountID == rec.DestinationID {
				return rep, fmt.Errorf("journal record %d: %w", i+1, ledger.ErrHoldSameAccount)
			}
			var held int64
			for _, h := range holds {
				if h.account == rec.AccountID && h.state == ledger.HoldActive &&
					(h.expiresAt == nil || h.expiresAt.After(rec.Timestamp)) {
					held += h.amount
				}
			}
			if rec.Amount > balances[rec.AccountID]-held {
				return rep, fmt.Errorf("journal record %d: %w: hold %s exceeds available balance", i+1, ledger.ErrInsufficientAvailable, rec.HoldID)
			}
			holds[rec.HoldID] = &plannedHold{
				account: rec.AccountID, destination: rec.DestinationID,
				currency: rec.Currency, amount: rec.Amount,
				state: ledger.HoldActive, expiresAt: rec.ExpiresAt,
			}
			holdKeys[rec.IdempotencyKey] = true
			rep.HoldsPlanned++

		case store.RecordHoldCaptured:
			h := holds[rec.HoldID]
			if h == nil {
				return rep, fmt.Errorf("journal record %d: %w: %s (not reserved earlier in journal)", i+1, ledger.ErrUnknownHold, rec.HoldID)
			}
			if h.state != ledger.HoldActive {
				return rep, fmt.Errorf("journal record %d: %w: capture of %s hold %s", i+1, ledger.ErrHoldNotActive, h.state, rec.HoldID)
			}
			if rec.Amount <= 0 || rec.Amount > h.amount {
				return rep, fmt.Errorf("journal record %d: %w: hold %s captured %d of %d", i+1, ledger.ErrCaptureExceedsHold, rec.HoldID, rec.Amount, h.amount)
			}
			if captureKeys[rec.IdempotencyKey] {
				return rep, fmt.Errorf("journal record %d: %w", i+1, ledger.ErrCaptureKeyReused)
			}
			if len(rec.Entries) != 2 || rec.Entries[0].Account != h.account ||
				rec.Entries[0].Amount != -rec.Amount || rec.Entries[1].Account != h.destination ||
				rec.Entries[1].Amount != rec.Amount {
				return rep, fmt.Errorf("journal record %d: hold_captured entries do not match hold %s", i+1, rec.HoldID)
			}
			captureKeys[rec.IdempotencyKey] = true
			if transactions[rec.TxID] != nil {
				return rep, fmt.Errorf("journal record %d: duplicate transaction id %q in journal", i+1, rec.TxID)
			}
			// A capture transaction is an ordinary transaction: it
			// can be refunded like any other (the hold stays
			// captured; the reversal is separate money movement).
			transactions[rec.TxID] = &plannedTx{
				currency: h.currency,
				entries: []ledger.Entry{
					{Account: h.account, Amount: -rec.Amount},
					{Account: h.destination, Amount: rec.Amount},
				},
			}
			balances[h.account] -= rec.Amount
			balances[h.destination] += rec.Amount
			h.state = ledger.HoldCaptured
			rep.HoldSettlements++

		case store.RecordHoldReleased, store.RecordHoldExpired:
			h := holds[rec.HoldID]
			if h == nil {
				return rep, fmt.Errorf("journal record %d: %w: %s (not reserved earlier in journal)", i+1, ledger.ErrUnknownHold, rec.HoldID)
			}
			if h.state != ledger.HoldActive {
				return rep, fmt.Errorf("journal record %d: %w: %s of %s hold %s", i+1, ledger.ErrHoldNotActive, rec.Type, h.state, rec.HoldID)
			}
			if rec.Type == store.RecordHoldReleased {
				h.state = ledger.HoldReleased
			} else {
				h.state = ledger.HoldExpired
			}
			rep.HoldSettlements++

		case store.RecordTransactionReversed:
			if rec.ReversalID == "" || rec.IdempotencyKey == "" {
				return rep, fmt.Errorf("journal record %d: transaction_reversed missing reversal id or key", i+1)
			}
			if reversalIDs[rec.ReversalID] || reversalKeys[rec.IdempotencyKey] {
				return rep, fmt.Errorf("journal record %d: duplicate reversal or reversal key %q in journal", i+1, rec.IdempotencyKey)
			}
			if keys[ledger.ReversalTxKey(rec.IdempotencyKey)] {
				return rep, fmt.Errorf("journal record %d: %w: key namespace collision", i+1, ledger.ErrReversalKeyReused)
			}
			original := transactions[rec.OriginalTxID]
			if original == nil {
				return rep, fmt.Errorf("journal record %d: %w: %s (not posted earlier in journal)", i+1, ledger.ErrUnknownTransaction, rec.OriginalTxID)
			}
			if original.isReversal {
				return rep, fmt.Errorf("journal record %d: %w: %s", i+1, ledger.ErrCannotReverseReversal, rec.OriginalTxID)
			}
			if rec.Currency != original.currency {
				return rep, fmt.Errorf("journal record %d: %w: reversal %s is %s, original is %s",
					i+1, ledger.ErrCurrencyMismatch, rec.ReversalID, rec.Currency, original.currency)
			}
			if err := ledger.ValidateReversalRequest(ledger.ReverseTransactionRequest{
				IdempotencyKey: rec.IdempotencyKey, OriginalTransactionID: rec.OriginalTxID,
				Amount: rec.Amount, Reason: rec.Reason,
			}); err != nil {
				return rep, fmt.Errorf("journal record %d: %w", i+1, err)
			}
			if rec.Amount <= 0 {
				return rep, fmt.Errorf("journal record %d: %w", i+1, ledger.ErrInvalidReversalAmount)
			}
			expected, originalAmount, err := ledger.ReversalEntriesFor(
				original.entries, rec.Amount, refunded[rec.OriginalTxID])
			if err != nil {
				return rep, fmt.Errorf("journal record %d: %w", i+1, err)
			}
			if rec.FullRemaining && rec.Amount != originalAmount-refunded[rec.OriginalTxID] {
				return rep, fmt.Errorf("journal record %d: reversal %s claims full remaining but refunds %d of %d remaining",
					i+1, rec.ReversalID, rec.Amount, originalAmount-refunded[rec.OriginalTxID])
			}
			if len(rec.Entries) != len(expected) {
				return rep, fmt.Errorf("journal record %d: reversal %s entries do not match the reversing entries", i+1, rec.ReversalID)
			}
			for j, e := range expected {
				if rec.Entries[j].Account != e.Account || rec.Entries[j].Amount != e.Amount {
					return rep, fmt.Errorf("journal record %d: reversal %s entries do not match the reversing entries", i+1, rec.ReversalID)
				}
			}
			if transactions[rec.TxID] != nil {
				return rep, fmt.Errorf("journal record %d: duplicate transaction id %q in journal", i+1, rec.TxID)
			}
			reversalIDs[rec.ReversalID] = true
			reversalKeys[rec.IdempotencyKey] = true
			keys[ledger.ReversalTxKey(rec.IdempotencyKey)] = true
			transactions[rec.TxID] = &plannedTx{currency: rec.Currency, entries: expected, isReversal: true}
			refunded[rec.OriginalTxID] += rec.Amount
			for _, e := range expected {
				balances[e.Account] += e.Amount
			}
			rep.ReversalsPlanned++

		default:
			return rep, fmt.Errorf("journal record %d: unknown record type %q", i+1, rec.Type)
		}
	}
	return rep, nil
}

// ImportJournal replays a Day 2 journal file and imports it into
// target, preserving transaction IDs and timestamps. It is idempotent
// end to end — accounts via EnsureAccount, transactions via their
// idempotency keys — so re-running after a partial failure, or running
// it twice by accident, converges instead of double-posting.
//
// A torn tail (crash mid-write in the journal era) is reported, not
// fatal: those bytes were never fsync-acknowledged, and the valid
// prefix is exactly the acknowledged history.
func ImportJournal(ctx context.Context, journal *store.Journal, target ImportTarget, opts ImportOptions) (ImportReport, error) {
	var records []store.Record
	res, err := journal.Replay(func(rec store.Record) error {
		records = append(records, rec)
		return nil
	})
	if err != nil {
		return ImportReport{}, fmt.Errorf("replay journal for import: %w", err)
	}

	rep, err := PlanImport(records)
	rep.TruncatedTail = res.Truncated
	rep.DryRun = opts.DryRun
	if err != nil {
		return rep, err
	}
	if opts.DryRun {
		return rep, nil
	}
	if target == nil {
		return rep, errors.New("journal import target is nil (only allowed with DryRun)")
	}

	for _, rec := range records {
		switch rec.Type {
		case store.RecordAccountOpened:
			created, err := target.EnsureAccount(ctx, rec.AccountID, rec.Currency)
			if err != nil {
				return rep, fmt.Errorf("import account %s: %w", rec.AccountID, err)
			}
			if created {
				rep.AccountsCreated++
			} else {
				rep.AccountsExisting++
			}
		case store.RecordTransactionPosted:
			entries := make([]ledger.Entry, len(rec.Entries))
			for j, e := range rec.Entries {
				entries[j] = ledger.Entry{Account: e.Account, Amount: e.Amount}
			}
			_, duplicate, err := target.PostImported(ctx, rec.TxID, rec.IdempotencyKey, rec.Currency, entries, rec.Timestamp)
			if err != nil {
				return rep, fmt.Errorf("import transaction %s: %w", rec.TxID, err)
			}
			if duplicate {
				rep.TransactionsDup++
			} else {
				rep.TransactionsAdded++
			}
		case store.RecordHoldReserved:
			duplicate, err := target.ReserveHoldImported(ctx, ledger.Hold{
				ID: rec.HoldID, AccountID: rec.AccountID,
				DestinationID: rec.DestinationID, Amount: rec.Amount,
				Currency: rec.Currency, State: ledger.HoldActive,
				IdempotencyKey: rec.IdempotencyKey,
				CreatedAt:      rec.Timestamp, ExpiresAt: rec.ExpiresAt,
			})
			if err != nil {
				return rep, fmt.Errorf("import hold %s: %w", rec.HoldID, err)
			}
			if duplicate {
				rep.HoldsDup++
			} else {
				rep.HoldsAdded++
			}
		case store.RecordHoldCaptured:
			if _, err := target.CaptureHoldImported(ctx, rec.HoldID,
				rec.IdempotencyKey, rec.TxID, rec.Amount, rec.Timestamp); err != nil {
				return rep, fmt.Errorf("import capture of hold %s: %w", rec.HoldID, err)
			}
		case store.RecordHoldReleased, store.RecordHoldExpired:
			state := ledger.HoldReleased
			if rec.Type == store.RecordHoldExpired {
				state = ledger.HoldExpired
			}
			if _, err := target.SettleHoldImported(ctx, rec.HoldID, state, rec.Timestamp); err != nil {
				return rep, fmt.Errorf("import settlement of hold %s: %w", rec.HoldID, err)
			}
		case store.RecordTransactionReversed:
			entries := make([]ledger.Entry, len(rec.Entries))
			for j, e := range rec.Entries {
				entries[j] = ledger.Entry{Account: e.Account, Amount: e.Amount}
			}
			duplicate, err := target.ReverseTransactionImported(ctx, ledger.Reversal{
				ID:                    rec.ReversalID,
				OriginalTransactionID: rec.OriginalTxID,
				TransactionID:         rec.TxID,
				Amount:                rec.Amount,
				Currency:              rec.Currency,
				Reason:                rec.Reason,
				IdempotencyKey:        rec.IdempotencyKey,
				FullRemaining:         rec.FullRemaining,
				Entries:               entries,
				CreatedAt:             rec.Timestamp,
			})
			if err != nil {
				return rep, fmt.Errorf("import reversal %s: %w", rec.ReversalID, err)
			}
			if duplicate {
				rep.ReversalsDup++
			} else {
				rep.ReversalsAdded++
			}
		}
	}
	return rep, nil
}
