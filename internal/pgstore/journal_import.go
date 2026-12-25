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
		}
	}
	return rep, nil
}
