package outbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory Store with the same lease contract as
// pgstore: claim leases due rows, settle requires the owner.
type fakeStore struct {
	mu     sync.Mutex
	events []Event
}

func (f *fakeStore) Claim(_ context.Context, owner string, limit int, now, leaseUntil time.Time) ([]Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Event
	for i := range f.events {
		ev := &f.events[i]
		if len(out) >= limit {
			break
		}
		if ev.PublishedAt != nil || ev.DeadLetteredAt != nil || ev.AvailableAt.After(now) {
			continue
		}
		if ev.LeaseUntil != nil && ev.LeaseUntil.After(now) {
			continue
		}
		ev.LeaseOwner = owner
		lu := leaseUntil
		ev.LeaseUntil = &lu
		out = append(out, *ev)
	}
	return out, nil
}

func (f *fakeStore) settle(id, owner string, apply func(*Event)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.events {
		ev := &f.events[i]
		if ev.ID != id {
			continue
		}
		if ev.LeaseOwner != owner || ev.PublishedAt != nil || ev.DeadLetteredAt != nil {
			return fmt.Errorf("%w: %s", ErrLeaseLost, id)
		}
		apply(ev)
		ev.LeaseOwner = ""
		ev.LeaseUntil = nil
		return nil
	}
	return fmt.Errorf("%w: %s", ErrLeaseLost, id)
}

func (f *fakeStore) MarkPublished(_ context.Context, id, owner string, at time.Time) error {
	return f.settle(id, owner, func(ev *Event) { ev.PublishedAt = &at })
}

func (f *fakeStore) MarkFailed(_ context.Context, id, owner string, cause error, next time.Time, dead bool) error {
	return f.settle(id, owner, func(ev *Event) {
		ev.Attempts++
		ev.AvailableAt = next
		ev.LastError = cause.Error()
		if dead {
			ev.DeadLetteredAt = &next
		}
	})
}

type fakePublisher struct {
	mu        sync.Mutex
	delivered []string
	failFor   map[string]error
}

func (p *fakePublisher) Publish(_ context.Context, ev Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.failFor[ev.ID]; err != nil {
		return err
	}
	p.delivered = append(p.delivered, ev.ID)
	return nil
}

func seedEvents(t *testing.T, n int, at time.Time) []Event {
	t.Helper()
	var out []Event
	for i := 0; i < n; i++ {
		ev, err := NewTransactionPosted(fmt.Sprintf("tx_%d", i), "EUR", nil, at)
		if err != nil {
			t.Fatal(err)
		}
		ev.Seq = int64(i + 1)
		out = append(out, ev)
	}
	return out
}

func testRelay(t *testing.T, store Store, pub Publisher, cfg Config) *Relay {
	t.Helper()
	if cfg.Owner == "" {
		cfg.Owner = "relay-test"
	}
	if cfg.Backoff.Base == 0 {
		cfg.Backoff = Backoff{Base: time.Second, Max: time.Minute} // no jitter
	}
	r, err := NewRelay(store, pub, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRelayPublishesInSeqOrder(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	events := seedEvents(t, 3, now)
	// Hand the store rows out of order; delivery must follow seq.
	events[0], events[2] = events[2], events[0]
	store := &fakeStore{events: events}
	pub := &fakePublisher{}
	r := testRelay(t, store, pub, Config{})
	r.now = func() time.Time { return now }

	res, err := r.PollOnce(context.Background())
	if err != nil || res.Claimed != 3 || res.Published != 3 {
		t.Fatalf("PollOnce = %+v, %v", res, err)
	}
	// events slice was shuffled; seq order is tx_0, tx_1, tx_2 by
	// construction in seedEvents.
	if len(pub.delivered) != 3 {
		t.Fatalf("delivered %v", pub.delivered)
	}
	bySeq := map[int64]string{}
	for _, ev := range store.events {
		bySeq[ev.Seq] = ev.ID
		if ev.PublishedAt == nil {
			t.Fatalf("event %s not marked published", ev.ID)
		}
	}
	for i, id := range pub.delivered {
		if id != bySeq[int64(i+1)] {
			t.Fatalf("delivery %d = %s, want seq %d event %s", i, id, i+1, bySeq[int64(i+1)])
		}
	}
	// Second poll: nothing left due.
	res, err = r.PollOnce(context.Background())
	if err != nil || res.Claimed != 0 {
		t.Fatalf("second PollOnce = %+v, %v", res, err)
	}
}

func TestRelayFailureBackoffThenDeadLetter(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	events := seedEvents(t, 2, now)
	store := &fakeStore{events: events}
	boom := errors.New("consumer down")
	pub := &fakePublisher{failFor: map[string]error{events[0].ID: boom}}
	r := testRelay(t, store, pub, Config{MaxAttempts: 2})
	r.now = func() time.Time { return now }

	// One poison event must not block the healthy one behind it.
	res, err := r.PollOnce(context.Background())
	if err != nil || res.Published != 1 || res.Failed != 1 || res.DeadLettered != 0 {
		t.Fatalf("PollOnce = %+v, %v", res, err)
	}
	failed := store.events[0]
	if failed.Attempts != 1 || !failed.AvailableAt.Equal(now.Add(time.Second)) ||
		failed.LastError != "consumer down" {
		t.Fatalf("failed event = %+v, want attempt 1 retrying at +1s", failed)
	}
	// Not due yet at the same instant.
	res, _ = r.PollOnce(context.Background())
	if res.Claimed != 0 {
		t.Fatalf("claimed %d before backoff elapsed", res.Claimed)
	}
	// Due again; second failure exhausts MaxAttempts=2.
	now = now.Add(2 * time.Second)
	res, err = r.PollOnce(context.Background())
	if err != nil || res.DeadLettered != 1 {
		t.Fatalf("PollOnce = %+v, %v, want dead-letter", res, err)
	}
	if store.events[0].DeadLetteredAt == nil || store.events[0].Attempts != 2 {
		t.Fatalf("event = %+v, want dead after 2 attempts", store.events[0])
	}
	// Dead letters are never claimed again.
	now = now.Add(time.Hour)
	res, _ = r.PollOnce(context.Background())
	if res.Claimed != 0 {
		t.Fatalf("dead letter claimed again: %+v", res)
	}
}

func TestRelayLeaseLostIsNotFatal(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	events := seedEvents(t, 1, now)
	store := &fakeStore{events: events}
	// Publisher that steals the lease mid-delivery, simulating a
	// lease expiry + reclaim by another relay.
	pub := publisherFunc(func(_ context.Context, ev Event) error {
		store.mu.Lock()
		store.events[0].LeaseOwner = "other-relay"
		store.mu.Unlock()
		return nil
	})
	r := testRelay(t, store, pub, Config{})
	r.now = func() time.Time { return now }
	res, err := r.PollOnce(context.Background())
	if err != nil || res.LeaseLost != 1 || res.Published != 0 {
		t.Fatalf("PollOnce = %+v, %v, want lease_lost=1 no error", res, err)
	}
}

type publisherFunc func(context.Context, Event) error

func (f publisherFunc) Publish(ctx context.Context, ev Event) error { return f(ctx, ev) }

func TestRelayConfigValidation(t *testing.T) {
	store := &fakeStore{}
	pub := &fakePublisher{}
	if _, err := NewRelay(nil, pub, Config{Owner: "x"}, nil); err == nil {
		t.Error("nil store should fail")
	}
	if _, err := NewRelay(store, nil, Config{Owner: "x"}, nil); err == nil {
		t.Error("nil publisher should fail")
	}
	if _, err := NewRelay(store, pub, Config{}, nil); err == nil {
		t.Error("empty owner should fail")
	}
	if _, err := NewRelay(store, pub, Config{
		Owner: "x", LeaseDuration: time.Second, PublishTimeout: time.Minute,
	}, nil); err == nil {
		t.Error("lease shorter than publish timeout should fail")
	}
}

func TestRelayRunStopsOnCancel(t *testing.T) {
	store := &fakeStore{}
	r := testRelay(t, store, &fakePublisher{}, Config{PollInterval: 5 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := r.Run(ctx); err != nil {
		t.Fatalf("Run = %v, want nil on cancel", err)
	}
}
