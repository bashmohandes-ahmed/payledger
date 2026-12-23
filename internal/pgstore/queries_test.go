package pgstore

import (
	"strings"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// These tests pin the SQL shape: bound parameters everywhere, correct
// placeholder numbering, and the clauses the correctness argument
// relies on (ON CONFLICT for idempotency, FOR UPDATE + ORDER BY for
// deadlock-free locking). They run without a database; behaviour
// against a real Postgres is the integration test's job.

func TestPlaceholders(t *testing.T) {
	if got := placeholders(1, 3); got != "$1, $2, $3" {
		t.Fatalf("placeholders(1,3) = %q", got)
	}
	if got := placeholders(5, 2); got != "$5, $6" {
		t.Fatalf("placeholders(5,2) = %q", got)
	}
	if got := placeholders(1, 1); got != "$1" {
		t.Fatalf("placeholders(1,1) = %q", got)
	}
}

func TestLockAccountsQuery(t *testing.T) {
	q, args := lockAccountsQuery([]string{"alice", "bob"})
	for _, want := range []string{"IN ($1, $2)", "ORDER BY id", "FOR UPDATE"} {
		if !strings.Contains(q, want) {
			t.Fatalf("lock query %q missing %q", q, want)
		}
	}
	if len(args) != 2 || args[0] != "alice" || args[1] != "bob" {
		t.Fatalf("lock args = %v", args)
	}
	// Account IDs must travel as parameters, never inside the SQL.
	if strings.Contains(q, "alice") {
		t.Fatalf("account id interpolated into SQL: %q", q)
	}
}

func TestInsertEntriesQuery(t *testing.T) {
	entries := []ledger.Entry{
		{Account: "alice", Amount: -2500},
		{Account: "bob", Amount: 2500},
	}
	q, args := insertEntriesQuery("tx_1", entries)
	if !strings.Contains(q, "VALUES ($1, $2, $3, $4), ($5, $6, $7, $8)") {
		t.Fatalf("entries query = %q", q)
	}
	want := []any{"tx_1", "alice", int64(-2500), 0, "tx_1", "bob", int64(2500), 1}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args[%d] = %v (%T), want %v (%T)", i, args[i], args[i], want[i], want[i])
		}
	}
}

func TestIdempotencyClausePresent(t *testing.T) {
	// Exactly-once posting rests on this clause; if someone refactors
	// it away, this test should be the thing that stops them.
	if !strings.Contains(queryInsertTransaction, "ON CONFLICT (idempotency_key) DO NOTHING") {
		t.Fatalf("insert transaction lost its idempotency clause:\n%s", queryInsertTransaction)
	}
	if !strings.Contains(queryInsertTransaction, "RETURNING id") {
		t.Fatalf("insert transaction must RETURNING id to detect duplicates:\n%s", queryInsertTransaction)
	}
	if !strings.Contains(queryApplyBalanceDelta, "ON CONFLICT (account_id) DO UPDATE") {
		t.Fatalf("balance delta must upsert:\n%s", queryApplyBalanceDelta)
	}
}
