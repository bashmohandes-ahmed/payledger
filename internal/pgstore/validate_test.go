package pgstore

import (
	"errors"
	"math"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

func TestValidatePost(t *testing.T) {
	good := []ledger.Entry{{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2500}}
	if err := ValidatePost("k1", "EUR", good); err != nil {
		t.Fatalf("valid posting rejected: %v", err)
	}

	cases := []struct {
		name     string
		key      string
		currency string
		entries  []ledger.Entry
		want     error
	}{
		{"empty key", "", "EUR", good, ErrEmptyIdempotencyKey},
		{"bad currency", "k", "eur", good, ledger.ErrInvalidCurrency},
		{"unsupported currency", "k", "XXX", good, ledger.ErrInvalidCurrency},
		{"no entries", "k", "EUR", nil, ledger.ErrEmptyEntries},
		{"zero amount", "k", "EUR",
			[]ledger.Entry{{Account: "alice", Amount: 0}, {Account: "bob", Amount: 0}},
			ledger.ErrZeroAmount},
		{"empty account", "k", "EUR",
			[]ledger.Entry{{Account: "", Amount: -1}, {Account: "bob", Amount: 1}},
			ledger.ErrEmptyAccountID},
		{"unbalanced", "k", "EUR",
			[]ledger.Entry{{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2400}},
			ledger.ErrUnbalanced},
		// MaxInt64 + 1 wraps to MinInt64; without the checked sum a
		// crafted entry set could wrap back to zero and look balanced.
		{"overflow", "k", "EUR",
			[]ledger.Entry{
				{Account: "alice", Amount: math.MaxInt64},
				{Account: "bob", Amount: 1},
				{Account: "carol", Amount: math.MinInt64},
			},
			ErrAmountOverflow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidatePost(tc.key, tc.currency, tc.entries); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDistinctAccountsSortedAndDeduped(t *testing.T) {
	entries := []ledger.Entry{
		{Account: "bob", Amount: 100},
		{Account: "alice", Amount: -150},
		{Account: "bob", Amount: 50},
	}
	got := distinctAccounts(entries)
	// Sorted order is what makes concurrent lock acquisition
	// deadlock-free; pin it down.
	if len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("distinctAccounts = %v, want [alice bob]", got)
	}
}

func TestAggregateByAccountNetsRepeatedAccounts(t *testing.T) {
	entries := []ledger.Entry{
		{Account: "alice", Amount: -150},
		{Account: "bob", Amount: 100},
		{Account: "bob", Amount: 50},
	}
	got := aggregateByAccount(entries)
	want := []ledger.Entry{{Account: "alice", Amount: -150}, {Account: "bob", Amount: 150}}
	if len(got) != len(want) {
		t.Fatalf("aggregate = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("aggregate[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}
