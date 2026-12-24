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
		`DROP TABLE IF EXISTS entries, account_balances, outbox_events, transactions, accounts, schema_migrations CASCADE`,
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
	if len(applied) != 3 {
		t.Fatalf("Migrate applied %v, want [1 2 3]", applied)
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

	// Roll everything back and re-apply: down migrations must work.
	rolled, err := s.MigrateDown(ctx, 0)
	if err != nil || len(rolled) != 3 {
		t.Fatalf("MigrateDown = %v, %v", rolled, err)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatalf("re-Migrate after down: %v", err)
	}
}
