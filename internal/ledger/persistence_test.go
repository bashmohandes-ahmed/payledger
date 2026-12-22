package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

func openJournal(t *testing.T, path string) *store.Journal {
	t.Helper()
	j, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return j
}

// The core durability promise: post, restart (close + Recover), and
// balances, idempotency and the transaction sequence are exactly as before.
func TestRecoverPreservesState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")

	j := openJournal(t, path)
	l := NewWithJournal(j)
	for _, id := range []string{"alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	id1, dup, err := l.Post("pay-123", "EUR", []Entry{{"alice", -2500}, {"bob", 2500}})
	if err != nil || dup {
		t.Fatalf("Post: id=%s dup=%v err=%v", id1, dup, err)
	}
	if _, _, err := l.Post("pay-124", "EUR", []Entry{{"bob", -500}, {"alice", 500}}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2 := openJournal(t, path)
	defer j2.Close()
	l2, res, err := Recover(j2)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if res.Applied != 4 || res.Truncated { // 2 accounts + 2 transactions
		t.Fatalf("replay result = %+v, want 4 applied, not truncated", res)
	}
	if b, _ := l2.Balance("alice"); b != -2000 {
		t.Errorf("alice balance after recover = %d, want -2000", b)
	}
	if b, _ := l2.Balance("bob"); b != 2000 {
		t.Errorf("bob balance after recover = %d, want 2000", b)
	}
	if l2.JournalLen() != 2 {
		t.Errorf("journal len after recover = %d, want 2", l2.JournalLen())
	}

	// A retry of a pre-restart payment is still recognised as a duplicate:
	// the idempotency map survived.
	idAgain, dup, err := l2.Post("pay-123", "EUR", []Entry{{"alice", -2500}, {"bob", 2500}})
	if err != nil || !dup || idAgain != id1 {
		t.Errorf("retry after recover: id=%s dup=%v err=%v, want %s duplicate", idAgain, dup, err, id1)
	}
	if b, _ := l2.Balance("bob"); b != 2000 {
		t.Errorf("bob balance after duplicate retry = %d, want 2000", b)
	}

	// The sequence continues instead of reissuing tx_000001.
	id3, _, err := l2.Post("pay-125", "EUR", []Entry{{"alice", -100}, {"bob", 100}})
	if err != nil {
		t.Fatal(err)
	}
	if id3 != "tx_000003" {
		t.Errorf("next tx id after recover = %s, want tx_000003", id3)
	}
}

// A torn tail (crash mid-write) must not lose the acknowledged records
// before it, and the recovered ledger must accept new posts afterwards.
func TestRecoverWithTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j := openJournal(t, path)
	l := NewWithJournal(j)
	_ = l.OpenAccount("alice", "EUR")
	_ = l.OpenAccount("bob", "EUR")
	if _, _, err := l.Post("pay-1", "EUR", []Entry{{"alice", -700}, {"bob", 700}}); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"crc":42,"data":{"type":"transaction_pos`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	j2 := openJournal(t, path)
	l2, res, err := Recover(j2)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !res.Truncated || res.Applied != 3 {
		t.Fatalf("replay result = %+v, want 3 applied, truncated", res)
	}
	if b, _ := l2.Balance("bob"); b != 700 {
		t.Errorf("bob balance = %d, want 700", b)
	}
	// Recover truncated the torn tail, so posting works immediately.
	if _, _, err := l2.Post("pay-2", "EUR", []Entry{{"alice", -300}, {"bob", 300}}); err != nil {
		t.Fatalf("Post after torn-tail recover: %v", err)
	}
	_ = j2.Close()

	// And that post is itself durable.
	j3 := openJournal(t, path)
	defer j3.Close()
	l3, res, err := Recover(j3)
	if err != nil {
		t.Fatalf("second Recover: %v", err)
	}
	if res.Truncated {
		t.Errorf("second replay still truncated: %+v", res)
	}
	if b, _ := l3.Balance("bob"); b != 1000 {
		t.Errorf("bob balance after second recover = %d, want 1000", b)
	}
}

// failingJournal simulates a disk that refuses writes.
type failingJournal struct{ err error }

func (f failingJournal) Append(store.Record) error { return f.err }

// Write-ahead means a journal failure aborts the mutation: no account, no
// balance change, no consumed idempotency key or sequence number.
func TestJournalFailureLeavesStateUnchanged(t *testing.T) {
	boom := errors.New("disk on fire")

	l := NewWithJournal(failingJournal{err: boom})
	if err := l.OpenAccount("alice", "EUR"); !errors.Is(err, boom) {
		t.Fatalf("OpenAccount err = %v, want wrapped boom", err)
	}
	if _, err := l.Balance("alice"); err != ErrUnknownAccount {
		t.Fatalf("alice should not exist after failed journal write, Balance err = %v", err)
	}

	// Same for Post, on a ledger whose accounts already exist in memory.
	l2 := New()
	_ = l2.OpenAccount("alice", "EUR")
	_ = l2.OpenAccount("bob", "EUR")
	l2.wal = failingJournal{err: boom}
	if _, _, err := l2.Post("pay-1", "EUR", []Entry{{"alice", -100}, {"bob", 100}}); !errors.Is(err, boom) {
		t.Fatalf("Post err = %v, want wrapped boom", err)
	}
	if b, _ := l2.Balance("bob"); b != 0 {
		t.Errorf("bob balance = %d, want 0 (post must not have applied)", b)
	}
	if l2.JournalLen() != 0 || l2.seq != 0 {
		t.Errorf("journal len = %d, seq = %d; want both 0", l2.JournalLen(), l2.seq)
	}
	// The idempotency key was not consumed: retrying once the disk is back
	// applies the payment as new, with the first transaction ID.
	l2.wal = nil
	id, dup, err := l2.Post("pay-1", "EUR", []Entry{{"alice", -100}, {"bob", 100}})
	if err != nil || dup || id != "tx_000001" {
		t.Errorf("retry after journal failure: id=%s dup=%v err=%v, want tx_000001 new", id, dup, err)
	}
}

func TestOpenAccountValidatesCurrency(t *testing.T) {
	l := New()
	for _, bad := range []string{"eur", "EU", "XXX", ""} {
		if err := l.OpenAccount("alice", bad); !errors.Is(err, ErrInvalidCurrency) {
			t.Errorf("OpenAccount currency %q err = %v, want ErrInvalidCurrency", bad, err)
		}
	}
	if err := l.OpenAccount("", "EUR"); err != ErrEmptyAccountID {
		t.Errorf("OpenAccount empty id err = %v, want ErrEmptyAccountID", err)
	}
	if err := l.OpenAccount("alice", "JPY"); err != nil {
		t.Errorf("OpenAccount JPY: %v", err)
	}
}
