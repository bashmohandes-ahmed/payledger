package ledger

import (
	"sync"
	"testing"
)

func setup(t *testing.T) *Ledger {
	t.Helper()
	l := New()
	for _, id := range []string{"alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func TestBalancedTransfer(t *testing.T) {
	l := setup(t)
	_, dup, err := l.Post("k1", "EUR", []Entry{{"alice", -2500}, {"bob", 2500}})
	if err != nil || dup {
		t.Fatalf("post: dup=%v err=%v", dup, err)
	}
	if b, _ := l.Balance("bob"); b != 2500 {
		t.Fatalf("bob balance = %d, want 2500", b)
	}
}

func TestUnbalancedRejected(t *testing.T) {
	l := setup(t)
	_, _, err := l.Post("k1", "EUR", []Entry{{"alice", -2500}, {"bob", 2400}})
	if err != ErrUnbalanced {
		t.Fatalf("err = %v, want ErrUnbalanced", err)
	}
}

func TestIdempotentRetryAppliesOnce(t *testing.T) {
	l := setup(t)
	e := []Entry{{"alice", -1000}, {"bob", 1000}}
	id1, _, _ := l.Post("same-key", "EUR", e)
	id2, dup, _ := l.Post("same-key", "EUR", e)
	if !dup || id1 != id2 {
		t.Fatalf("retry: id1=%s id2=%s dup=%v", id1, id2, dup)
	}
	if b, _ := l.Balance("bob"); b != 1000 {
		t.Fatalf("bob balance = %d, want 1000 (applied once)", b)
	}
}

func TestCurrencyMismatchRejected(t *testing.T) {
	l := setup(t)
	_ = l.OpenAccount("carol", "USD")
	_, _, err := l.Post("k1", "EUR", []Entry{{"alice", -100}, {"carol", 100}})
	if err == nil {
		t.Fatal("expected currency mismatch error")
	}
}

func TestConcurrentPostsConserveMoney(t *testing.T) {
	l := setup(t)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "k" + string(rune(i)) + "-" + string(rune(i*7))
			_, _, _ = l.Post(key, "EUR", []Entry{{"alice", -10}, {"bob", 10}})
		}(i)
	}
	wg.Wait()
	a, _ := l.Balance("alice")
	b, _ := l.Balance("bob")
	if a+b != 0 {
		t.Fatalf("money not conserved: alice=%d bob=%d", a, b)
	}
}
