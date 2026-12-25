package ledger

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// Holds survive restart exactly like postings: an active hold still
// reserves after recovery, a captured hold still links its
// transaction and recognises capture retries, and hold IDs continue
// instead of being reissued.
func TestRecoverPreservesHolds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j := openJournal(t, path)
	l := NewWithJournal(j)
	for _, id := range []string{"external", "alice", "bob"} {
		if err := l.OpenAccount(id, "EUR"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := l.Post("fund-1", "EUR", []Entry{{"external", -10000}, {"alice", 10000}}); err != nil {
		t.Fatal(err)
	}
	active := reserve(t, l, "auth-active", 3000)
	toCapture := reserve(t, l, "auth-capture", 4000)
	_, captureTx, _, err := l.CaptureHold(toCapture.ID, "cap-1", 2500)
	if err != nil {
		t.Fatal(err)
	}
	toRelease := reserve(t, l, "auth-release", 1000)
	if _, _, err := l.ReleaseHold(toRelease.ID); err != nil {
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
	// 3 accounts + funding + 3 reserves + capture + release.
	if res.Applied != 9 || res.Truncated {
		t.Fatalf("replay = %+v, want 9 applied", res)
	}
	// alice posted 10000-2500, still holding 3000.
	if b, _ := l2.Balances("alice"); b.Posted != 7500 || b.Held != 3000 || b.Available != 4500 {
		t.Fatalf("alice after recover = %+v", b)
	}
	if b, _ := l2.Balance("bob"); b != 2500 {
		t.Fatalf("bob after recover = %d", b)
	}
	got, err := l2.GetHold(toCapture.ID)
	if err != nil || got.State != HoldCaptured || got.CapturedAmount != 2500 || got.CaptureTxID != captureTx {
		t.Fatalf("captured hold after recover = %+v, %v", got, err)
	}
	// Capture retry after restart is still a duplicate, not a
	// second payment.
	if _, tx, dup, err := l2.CaptureHold(toCapture.ID, "cap-1", 2500); err != nil || !dup || tx != captureTx {
		t.Fatalf("capture retry after recover: tx=%s dup=%v err=%v", tx, dup, err)
	}
	// Reserve retry after restart returns the same active hold.
	if again, dup, err := l2.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-active", AccountID: "alice", DestinationID: "bob", Amount: 3000,
	}); err != nil || !dup || again.ID != active.ID {
		t.Fatalf("reserve retry after recover: %+v dup=%v err=%v", again, dup, err)
	}
	// Released stays released; new holds continue the ID sequence.
	if got, _ := l2.GetHold(toRelease.ID); got.State != HoldReleased {
		t.Fatalf("released hold after recover = %+v", got)
	}
	fresh := reserve(t, l2, "auth-new", 100)
	if fresh.ID != "hold_000004" {
		t.Fatalf("next hold id = %s, want hold_000004", fresh.ID)
	}
	// And the surviving active hold can still capture.
	if _, _, _, err := l2.CaptureHold(active.ID, "cap-2", 0); err != nil {
		t.Fatalf("capture recovered hold: %v", err)
	}
	if b, _ := l2.Balance("bob"); b != 5500 {
		t.Fatalf("bob after capturing recovered hold = %d, want 5500", b)
	}
}

// Expiry is journaled when materialised, so a hold that expired
// before shutdown does not come back active after recovery — even
// though recovery itself runs at a later wall-clock time.
func TestRecoverPreservesHoldExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	j := openJournal(t, path)
	l := NewWithJournal(j)
	l.now = func() time.Time { return now }
	for _, id := range []string{"external", "alice", "bob"} {
		_ = l.OpenAccount(id, "EUR")
	}
	_, _, _ = l.Post("fund-1", "EUR", []Entry{{"external", -5000}, {"alice", 5000}})
	expires := now.Add(time.Hour)
	h, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob",
		Amount: 5000, ExpiresAt: &expires,
	})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if n, err := l.ExpireHolds(); err != nil || n != 1 {
		t.Fatalf("ExpireHolds = %d, %v", n, err)
	}
	_ = j.Close()

	j2 := openJournal(t, path)
	defer j2.Close()
	l2, _, err := Recover(j2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := l2.GetHold(h.ID)
	if err != nil || got.State != HoldExpired {
		t.Fatalf("hold after recover = %+v, %v; want expired", got, err)
	}
	if b, _ := l2.Balances("alice"); b.Available != 5000 || b.Held != 0 {
		t.Fatalf("alice after recover = %+v", b)
	}
}

// A journal failure during reserve/capture leaves holds, balances
// and idempotency exactly as they were, so the client can retry.
func TestHoldJournalFailureLeavesStateUnchanged(t *testing.T) {
	boom := errors.New("disk on fire")
	l := funded(t)
	l.wal = failingJournal{err: boom}
	if _, _, err := l.ReserveHold(ReserveHoldRequest{
		IdempotencyKey: "auth-1", AccountID: "alice", DestinationID: "bob", Amount: 1000,
	}); !errors.Is(err, boom) {
		t.Fatalf("reserve err = %v, want wrapped boom", err)
	}
	if b, _ := l.Balances("alice"); b.Held != 0 {
		t.Fatalf("failed reserve still held funds: %+v", b)
	}
	l.wal = nil
	h := reserve(t, l, "auth-1", 1000) // same key now succeeds as new
	if h.ID != "hold_000001" {
		t.Fatalf("hold id after failed reserve = %s, want hold_000001", h.ID)
	}
	l.wal = failingJournal{err: boom}
	if _, _, _, err := l.CaptureHold(h.ID, "cap-1", 0); !errors.Is(err, boom) {
		t.Fatalf("capture err = %v, want wrapped boom", err)
	}
	if got, _ := l.GetHold(h.ID); got.State != HoldActive {
		t.Fatalf("failed capture settled the hold: %+v", got)
	}
	if b, _ := l.Balance("bob"); b != 0 {
		t.Fatalf("failed capture moved money: bob=%d", b)
	}
	l.wal = nil
	if _, _, dup, err := l.CaptureHold(h.ID, "cap-1", 0); err != nil || dup {
		t.Fatalf("capture retry after journal failure: dup=%v err=%v", dup, err)
	}
}
