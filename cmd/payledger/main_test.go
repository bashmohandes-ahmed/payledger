package main

import (
	"context"
	"strings"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

func envOf(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// The journal default must keep working exactly as Day 2 left it:
// PAYLEDGER_JOURNAL=off serves from memory with the same semantics.
func TestOpenServiceJournalDefault(t *testing.T) {
	svc, closeFn, err := openService(envOf(map[string]string{"PAYLEDGER_JOURNAL": "off"}))
	if err != nil {
		t.Fatalf("openService: %v", err)
	}
	defer closeFn()

	ctx := context.Background()
	for _, id := range []string{"alice", "bob"} {
		if err := svc.OpenAccount(ctx, id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	_, dup, err := svc.Post(ctx, "pay-123", "EUR", []ledger.Entry{
		{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2500},
	})
	if err != nil || dup {
		t.Fatalf("Post dup=%v err=%v", dup, err)
	}
	if b, err := svc.Balance(ctx, "bob"); err != nil || b != 2500 {
		t.Fatalf("bob balance = %d, %v", b, err)
	}
}

// Setting PAYLEDGER_DATABASE_URL in a build without a driver must
// fail fast with instructions — never silently fall back to the
// journal, which would split the ledger across two stores.
func TestOpenServicePostgresWithoutDriverFailsFast(t *testing.T) {
	_, _, err := openService(envOf(map[string]string{
		"PAYLEDGER_DATABASE_URL": "postgres://localhost/payledger",
	}))
	if err == nil {
		t.Fatal("expected startup error when no postgres driver is compiled in")
	}
	if !strings.Contains(err.Error(), "pgxdriver") {
		t.Fatalf("error should explain the driver build tag, got: %v", err)
	}
}
