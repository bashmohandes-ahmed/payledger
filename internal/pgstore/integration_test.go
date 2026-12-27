package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// Live-Postgres integration test. It is skipped unless
// PAYLEDGER_TEST_DATABASE_URL points at a DISPOSABLE database (the
// test drops and recreates the PayLedger tables), and it needs a
// driver compiled in:
//
//	go get github.com/jackc/pgx/v5
//	PAYLEDGER_TEST_DATABASE_URL=postgres://localhost/payledger_test \
//	  go test -tags pgxdriver ./internal/pgstore/ -run Integration -v
//
// PAYLEDGER_TEST_DRIVER overrides the driver name (default "pgx").
// If the env var is set but the driver is missing, the test fails
// loudly instead of skipping: an operator who asked for integration
// coverage should not get a silent green.
func TestIntegrationPostgresStore(t *testing.T) {
	dsn := os.Getenv("PAYLEDGER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("PAYLEDGER_TEST_DATABASE_URL not set; skipping live Postgres integration test")
	}
	driver := os.Getenv("PAYLEDGER_TEST_DRIVER")
	if driver == "" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		if strings.Contains(err.Error(), "unknown driver") {
			t.Fatalf("driver %q not compiled in: go get github.com/jackc/pgx/v5 && go test -tags pgxdriver ... (%v)", driver, err)
		}
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s := New(db)
	if err := s.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	// Disposable database only: start from a clean schema, and prove
	// down-then-up migrations work by rolling back and re-applying.
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS entries, account_balances, outbox_events, holds, reversals, transactions, accounts, schema_migrations CASCADE`,
		`DROP FUNCTION IF EXISTS payledger_check_transaction_balanced() CASCADE`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("reset test schema: %v", err)
		}
	}
	applied, err := s.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if len(applied) != 5 {
		t.Fatalf("Migrate applied %v, want [1 2 3 4 5]", applied)
	}
	if again, err := s.Migrate(ctx); err != nil || len(again) != 0 {
		t.Fatalf("second Migrate = %v, %v; want no-op", again, err)
	}
	if err := s.CheckMigrated(ctx); err != nil {
		t.Fatalf("CheckMigrated: %v", err)
	}

	// Accounts.
	for _, id := range []string{"alice", "bob"} {
		if err := s.OpenAccount(ctx, id, "EUR"); err != nil {
			t.Fatalf("OpenAccount %s: %v", id, err)
		}
	}
	if err := s.OpenAccount(ctx, "alice", "EUR"); !errors.Is(err, ledger.ErrAccountExists) {
		t.Fatalf("duplicate OpenAccount err = %v", err)
	}
	if _, err := s.EnsureAccount(ctx, "alice", "USD"); !errors.Is(err, ledger.ErrCurrencyMismatch) {
		t.Fatalf("EnsureAccount currency conflict err = %v", err)
	}

	// Posting + idempotent retry.
	entries := []ledger.Entry{{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2500}}
	id1, dup, err := s.Post(ctx, "pay-123", "EUR", entries)
	if err != nil || dup {
		t.Fatalf("Post: id=%s dup=%v err=%v", id1, dup, err)
	}
	id2, dup, err := s.Post(ctx, "pay-123", "EUR", entries)
	if err != nil || !dup || id2 != id1 {
		t.Fatalf("retry: id=%s dup=%v err=%v, want original id with dup=true", id2, dup, err)
	}
	if b, err := s.Balance(ctx, "bob"); err != nil || b != 2500 {
		t.Fatalf("bob balance = %d, %v; want 2500", b, err)
	}
	maintained, recomputed, ok, err := s.VerifyBalance(ctx, "bob")
	if err != nil || !ok || maintained != recomputed {
		t.Fatalf("VerifyBalance = %d/%d ok=%v err=%v", maintained, recomputed, ok, err)
	}
	if _, err := s.Balance(ctx, "ghost"); !errors.Is(err, ledger.ErrUnknownAccount) {
		t.Fatalf("unknown balance err = %v", err)
	}
	if _, _, err := s.Post(ctx, "bad-1", "EUR", []ledger.Entry{
		{Account: "alice", Amount: -100}, {Account: "ghost", Amount: 100},
	}); !errors.Is(err, ledger.ErrUnknownAccount) {
		t.Fatalf("post to unknown account err = %v", err)
	}

	// Journal import into the same database, then again (idempotent).
	journalPath := filepath.Join(t.TempDir(), "payledger.journal")
	writeJournal(t, journalPath) // alice/bob, pay-123, pay-124
	j, err := store.Open(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	rep, err := ImportJournal(ctx, j, s, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportJournal: %v", err)
	}
	// pay-123 already posted above (duplicate); pay-124 is new.
	if rep.TransactionsAdded != 1 || rep.TransactionsDup != 1 {
		t.Fatalf("import report = %+v", rep)
	}
	if b, _ := s.Balance(ctx, "bob"); b != 2000 {
		t.Fatalf("bob balance after import = %d, want 2000", b)
	}

	// Outbox (Day 4): account_opened x2 + transaction_posted x1 were
	// enqueued in their posting transactions. The duplicate retry,
	// the failed posting and the journal import enqueued nothing.
	stats, err := s.OutboxStats(ctx, time.Now().UTC())
	if err != nil || stats.Pending != 3 || stats.Published != 0 {
		t.Fatalf("OutboxStats = %+v, %v; want 3 pending", stats, err)
	}
	now := time.Now().UTC()
	claimed, err := s.Claim(ctx, "integration-relay", 10, now, now.Add(time.Minute))
	if err != nil || len(claimed) != 3 {
		t.Fatalf("Claim = %d events, %v; want 3", len(claimed), err)
	}
	types := map[string]int{}
	for _, ev := range claimed {
		types[string(ev.Type)]++
	}
	if types["account_opened"] != 2 || types["transaction_posted"] != 1 {
		t.Fatalf("claimed types = %v", types)
	}
	// A second relay cannot claim leased rows.
	if again, err := s.Claim(ctx, "other-relay", 10, now, now.Add(time.Minute)); err != nil || len(again) != 0 {
		t.Fatalf("second Claim = %d, %v; want 0 while leased", len(again), err)
	}
	// Settle one published, one failed (backoff), one dead-lettered;
	// wrong-owner settle must lose the lease check.
	if err := s.MarkPublished(ctx, claimed[0].ID, "other-relay", now); err == nil {
		t.Fatal("MarkPublished by non-owner should fail")
	}
	if err := s.MarkPublished(ctx, claimed[0].ID, "integration-relay", now); err != nil {
		t.Fatalf("MarkPublished: %v", err)
	}
	if err := s.MarkFailed(ctx, claimed[1].ID, "integration-relay",
		errors.New("consumer down"), now.Add(time.Hour), false); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	if err := s.MarkFailed(ctx, claimed[2].ID, "integration-relay",
		errors.New("poison"), now, true); err != nil {
		t.Fatalf("MarkFailed dead: %v", err)
	}
	dead, err := s.DeadLetters(ctx, 10)
	if err != nil || len(dead) != 1 || dead[0].ID != claimed[2].ID {
		t.Fatalf("DeadLetters = %+v, %v", dead, err)
	}
	if err := s.RequeueDeadLetter(ctx, claimed[2].ID, now); err != nil {
		t.Fatalf("RequeueDeadLetter: %v", err)
	}
	stats, err = s.OutboxStats(ctx, now)
	if err != nil || stats.Pending != 2 || stats.Published != 1 || stats.DeadLettered != 0 {
		t.Fatalf("OutboxStats after settle = %+v, %v", stats, err)
	}

	// Holds (Day 5): bob has 2000 posted. Reserve 1500 to alice,
	// available drops; over-reserve refused; partial capture moves
	// 1000 and frees the rest; release and expiry settle cleanly.
	hold, dup, err := s.ReserveHold(ctx, ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "bob", DestinationID: "alice", Amount: 1500,
	})
	if err != nil || dup {
		t.Fatalf("ReserveHold: %+v dup=%v err=%v", hold, dup, err)
	}
	if again, dup, err := s.ReserveHold(ctx, ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "bob", DestinationID: "alice", Amount: 1500,
	}); err != nil || !dup || again.ID != hold.ID {
		t.Fatalf("reserve retry: %+v dup=%v err=%v", again, dup, err)
	}
	if b, err := s.AccountBalances(ctx, "bob"); err != nil || b.Posted != 2000 || b.Held != 1500 || b.Available != 500 {
		t.Fatalf("bob balances with hold = %+v, %v", b, err)
	}
	if _, _, err := s.ReserveHold(ctx, ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-2", AccountID: "bob", DestinationID: "alice", Amount: 501,
	}); !errors.Is(err, ledger.ErrInsufficientAvailable) {
		t.Fatalf("over-reserve err = %v", err)
	}
	if _, _, err := s.Post(ctx, "spend-held", "EUR", []ledger.Entry{
		{Account: "bob", Amount: -1000}, {Account: "alice", Amount: 1000},
	}); !errors.Is(err, ledger.ErrInsufficientAvailable) {
		t.Fatalf("posting into held funds err = %v", err)
	}
	captured, captureTx, dup, err := s.CaptureHold(ctx, hold.ID, "cap-1", 1000)
	if err != nil || dup || captured.CapturedAmount != 1000 || captured.CaptureTxID != captureTx {
		t.Fatalf("CaptureHold: %+v tx=%s dup=%v err=%v", captured, captureTx, dup, err)
	}
	if _, tx, dup, err := s.CaptureHold(ctx, hold.ID, "cap-1", 1000); err != nil || !dup || tx != captureTx {
		t.Fatalf("capture retry: tx=%s dup=%v err=%v", tx, dup, err)
	}
	if _, _, _, err := s.CaptureHold(ctx, hold.ID, "cap-other", 500); !errors.Is(err, ledger.ErrHoldNotActive) {
		t.Fatalf("second capture err = %v", err)
	}
	if b, _ := s.AccountBalances(ctx, "bob"); b.Posted != 1000 || b.Held != 0 || b.Available != 1000 {
		t.Fatalf("bob after partial capture = %+v", b)
	}
	rel, _, err := s.ReserveHold(ctx, ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-3", AccountID: "bob", DestinationID: "alice", Amount: 400,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, dup, err := s.ReleaseHold(ctx, rel.ID); err != nil || dup {
		t.Fatalf("ReleaseHold dup=%v err=%v", dup, err)
	}
	if _, dup, err := s.ReleaseHold(ctx, rel.ID); err != nil || !dup {
		t.Fatalf("re-release dup=%v err=%v", dup, err)
	}
	expiring, _, err := s.ReserveHold(ctx, ledger.ReserveHoldRequest{
		IdempotencyKey: "auth-4", AccountID: "bob", DestinationID: "alice", Amount: 100,
		ExpiresAt: func() *time.Time { v := time.Now().UTC().Add(time.Hour); return &v }(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.ExpireHolds(ctx, time.Now().UTC().Add(2*time.Hour)); err != nil || n != 1 {
		t.Fatalf("ExpireHolds = %d, %v; want 1", n, err)
	}
	if got, err := s.GetHold(ctx, expiring.ID); err != nil || got.State != ledger.HoldExpired {
		t.Fatalf("expired hold = %+v, %v", got, err)
	}
	// Hold events joined the outbox: reserved x3, captured, released,
	// expired, plus the capture's transaction_posted.
	stats, err = s.OutboxStats(ctx, time.Now().UTC())
	if err != nil || stats.Pending != 2+7 {
		t.Fatalf("OutboxStats after holds = %+v, %v; want 9 pending (2 left + 7 hold/capture)", stats, err)
	}

	// Reversals (Day 6): refund part of the capture transaction,
	// then the remainder. The capture is an ordinary transaction;
	// the hold stays captured. Bob has 1000 posted, alice -1000.
	partial, dup, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: captureTx, Amount: 400,
		Reason: "item returned",
	})
	if err != nil || dup || partial.Reversal.Amount != 400 ||
		partial.OriginalAmount != 1000 || partial.RefundedAmount != 400 ||
		partial.RemainingRefundable != 600 {
		t.Fatalf("partial refund = %+v dup=%v err=%v", partial, dup, err)
	}
	if again, dup, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: captureTx, Amount: 400,
		Reason: "item returned",
	}); err != nil || !dup || again.Reversal.ID != partial.Reversal.ID {
		t.Fatalf("refund retry = %+v dup=%v err=%v", again, dup, err)
	}
	if _, _, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-1", OriginalTransactionID: captureTx, Amount: 401,
		Reason: "item returned",
	}); !errors.Is(err, ledger.ErrReversalKeyReused) {
		t.Fatalf("refund key conflict err = %v", err)
	}
	if _, _, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-2", OriginalTransactionID: captureTx, Amount: 601,
	}); !errors.Is(err, ledger.ErrRefundExceedsOriginal) {
		t.Fatalf("over-refund err = %v", err)
	}
	if _, _, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "undo", OriginalTransactionID: partial.Reversal.TransactionID, Amount: 400,
	}); !errors.Is(err, ledger.ErrCannotReverseReversal) {
		t.Fatalf("reverse-of-reversal err = %v", err)
	}
	if _, _, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "ghost", OriginalTransactionID: "tx_nope", Amount: 1,
	}); !errors.Is(err, ledger.ErrUnknownTransaction) {
		t.Fatalf("refund unknown tx err = %v", err)
	}
	if view, err := s.GetTransaction(ctx, captureTx); err != nil ||
		view.RefundedAmount != 400 || view.RemainingRefundable != 600 ||
		len(view.Reversals) != 1 || view.Reversals[0].ID != partial.Reversal.ID {
		t.Fatalf("capture tx view = %+v, %v", view, err)
	}
	if view, err := s.GetReversal(ctx, partial.Reversal.ID); err != nil ||
		view.Reversal.Reason != "item returned" || view.RemainingRefundable != 600 {
		t.Fatalf("reversal view = %+v, %v", view, err)
	}
	rest, dup, err := s.ReverseTransaction(ctx, ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-3", OriginalTransactionID: captureTx, Amount: 0,
	})
	if err != nil || dup || rest.Reversal.Amount != 600 || rest.RemainingRefundable != 0 {
		t.Fatalf("full-remaining refund = %+v dup=%v err=%v", rest, dup, err)
	}
	if b, _ := s.Balance(ctx, "bob"); b != 2000 {
		t.Fatalf("bob after refunds = %d, want 2000 (capture fully refunded)", b)
	}
	if b, _ := s.Balance(ctx, "alice"); b != -2000 {
		t.Fatalf("alice after refunds = %d, want -2000", b)
	}
	// Each refund enqueued transaction_posted + transaction_reversed;
	// retries and refused refunds enqueued nothing.
	stats, err = s.OutboxStats(ctx, time.Now().UTC())
	if err != nil || stats.Pending != 9+4 {
		t.Fatalf("OutboxStats after reversals = %+v, %v; want 13 pending (9 + 2x2 refund events)", stats, err)
	}

	// Journal import carries reversals: a journal-era payment and
	// partial refund import with IDs preserved, emit no events, and
	// re-import as duplicates.
	revJournalPath := filepath.Join(t.TempDir(), "reversals.journal")
	rj, err := store.Open(revJournalPath)
	if err != nil {
		t.Fatal(err)
	}
	rl := ledger.NewWithJournal(rj)
	for _, id := range []string{"alice", "bob"} {
		if err := rl.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	journalPay, _, err := rl.Post("pay-200", "EUR", []ledger.Entry{
		{Account: "alice", Amount: -700}, {Account: "bob", Amount: 700},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rl.ReverseTransaction(ledger.ReverseTransactionRequest{
		IdempotencyKey: "refund-200", OriginalTransactionID: journalPay, Amount: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := rj.Close(); err != nil {
		t.Fatal(err)
	}
	rj2, err := store.Open(revJournalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rj2.Close()
	rep, err = ImportJournal(ctx, rj2, s, ImportOptions{})
	if err != nil {
		t.Fatalf("import journal with reversal: %v", err)
	}
	if rep.ReversalsPlanned != 1 || rep.ReversalsAdded != 1 || rep.ReversalsDup != 0 {
		t.Fatalf("reversal import report = %+v", rep)
	}
	if b, _ := s.Balance(ctx, "bob"); b != 2500 { // 2000 + 700 - 200
		t.Fatalf("bob after reversal import = %d, want 2500", b)
	}
	rj3, err := store.Open(revJournalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rj3.Close()
	rep, err = ImportJournal(ctx, rj3, s, ImportOptions{})
	if err != nil {
		t.Fatalf("re-import journal with reversal: %v", err)
	}
	if rep.ReversalsAdded != 0 || rep.ReversalsDup != 1 {
		t.Fatalf("reversal re-import report = %+v", rep)
	}
	if b, _ := s.Balance(ctx, "bob"); b != 2500 {
		t.Fatalf("re-import moved money: bob = %d", b)
	}
	stats, err = s.OutboxStats(ctx, time.Now().UTC())
	if err != nil || stats.Pending != 13 {
		t.Fatalf("OutboxStats after reversal import = %+v, %v; want still 13 (import emits nothing)", stats, err)
	}

	// Roll everything back and re-apply: down migrations must work.
	rolled, err := s.MigrateDown(ctx, 0)
	if err != nil || len(rolled) != 5 {
		t.Fatalf("MigrateDown = %v, %v", rolled, err)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatalf("re-Migrate after down: %v", err)
	}
}
