package webhook

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

func TestMemoryStoreRegisterEndpoint(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	// ID and timestamps are generated when omitted; the filter is
	// deduplicated without reordering it.
	ep := validEndpoint()
	ep.ID = ""
	ep.EventTypes = []outbox.EventType{
		outbox.EventTransactionPosted, outbox.EventTransactionPosted,
		outbox.EventHoldReserved,
	}
	registered, err := store.RegisterEndpoint(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	if registered.ID == "" || registered.CreatedAt.IsZero() {
		t.Fatalf("registration should stamp id/timestamps: %+v", registered)
	}
	if len(registered.EventTypes) != 2 {
		t.Fatalf("filter not deduplicated: %v", registered.EventTypes)
	}

	// Same ID again is a conflict, not a silent overwrite of the
	// secret/URL.
	if _, err := store.RegisterEndpoint(ctx, registered); !errors.Is(err, ErrEndpointExists) {
		t.Fatalf("re-register: err = %v, want ErrEndpointExists", err)
	}
	if _, err := store.Endpoint(ctx, "nope"); !errors.Is(err, ErrEndpointNotFound) {
		t.Fatalf("unknown endpoint: err = %v, want ErrEndpointNotFound", err)
	}

	// Mutating the caller's slices after registration must not
	// change what the dispatcher signs with.
	ep.Secret[0] = 'X'
	ep.EventTypes[0] = outbox.EventAccountOpened
	stored, err := store.Endpoint(ctx, registered.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Secret[0] == 'X' || stored.EventTypes[0] == outbox.EventAccountOpened {
		t.Fatal("store shares slices with the caller")
	}
	// And mutating a returned copy must not change the store.
	stored.Secret[0] = 'Y'
	again, _ := store.Endpoint(ctx, registered.ID)
	if again.Secret[0] == 'Y' {
		t.Fatal("store hands out its own secret slice")
	}
}

func TestMemoryStoreEnqueueAndClaim(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	if _, err := store.RegisterEndpoint(ctx, validEndpoint()); err != nil {
		t.Fatal(err)
	}

	d := pendingDelivery()
	if err := store.Enqueue(ctx, d); err != nil {
		t.Fatal(err)
	}
	// One delivery per (endpoint, event): a repeat fan-out collides
	// instead of double-delivering.
	dup := pendingDelivery()
	dup.ID = "whd_2"
	if err := store.Enqueue(ctx, dup); !errors.Is(err, ErrDuplicateDelivery) {
		t.Fatalf("duplicate pair: err = %v, want ErrDuplicateDelivery", err)
	}
	// Unknown endpoint and non-pending records are refused.
	orphan := pendingDelivery()
	orphan.ID, orphan.EndpointID = "whd_3", "ghost"
	if err := store.Enqueue(ctx, orphan); !errors.Is(err, ErrEndpointNotFound) {
		t.Fatalf("orphan delivery: err = %v, want ErrEndpointNotFound", err)
	}
	settled := pendingDelivery()
	settled.ID, settled.EventID = "whd_4", "evt_2"
	settled.Event = testEvent("evt_2", outbox.EventTransactionPosted)
	settled.Status = StatusDelivered
	at := deliveryBase
	settled.DeliveredAt = &at
	if err := store.Enqueue(ctx, settled); err == nil {
		t.Fatal("enqueueing an already-delivered record should fail")
	}

	// Not due yet, then due; claimed once, not twice.
	if claimed, _ := store.ClaimDue(ctx, deliveryBase.Add(-time.Second), 10); len(claimed) != 0 {
		t.Fatalf("claimed %d before due time", len(claimed))
	}
	claimed, err := store.ClaimDue(ctx, deliveryBase, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimDue = %v, %v", claimed, err)
	}
	if again, _ := store.ClaimDue(ctx, deliveryBase, 10); len(again) != 0 {
		t.Fatal("claimed delivery handed out twice")
	}
	// Releasing the claim makes it claimable again (shutdown path).
	if err := store.ReleaseClaim(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if claimed, _ := store.ClaimDue(ctx, deliveryBase, 10); len(claimed) != 1 {
		t.Fatal("released delivery should be claimable again")
	}

	// Recording the outcome settles it and frees the claim.
	recorded, err := store.RecordOutcome(ctx, d.ID, AttemptOutcome{
		Kind: OutcomeDelivered, At: deliveryBase, StatusCode: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if recorded.Status != StatusDelivered || recorded.Attempt != 1 {
		t.Fatalf("recorded = %+v", recorded)
	}
	if claimed, _ := store.ClaimDue(ctx, deliveryBase.Add(time.Hour), 10); len(claimed) != 0 {
		t.Fatal("delivered delivery claimed again")
	}
	if _, err := store.RecordOutcome(ctx, "whd_missing", AttemptOutcome{
		Kind: OutcomeDelivered, At: deliveryBase, StatusCode: 200,
	}); !errors.Is(err, ErrDeliveryNotFound) {
		t.Fatalf("unknown delivery: err = %v, want ErrDeliveryNotFound", err)
	}
}

func TestMemoryStoreDeliveryLogFilters(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	other := validEndpoint()
	other.ID = "billing"
	for _, ep := range []Endpoint{validEndpoint(), other} {
		if _, err := store.RegisterEndpoint(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}
	// evt_1 goes to both endpoints, evt_2 only to checkout.
	for i, pair := range [][2]string{
		{"checkout", "evt_1"}, {"billing", "evt_1"}, {"checkout", "evt_2"},
	} {
		d := pendingDelivery()
		d.ID = fmt.Sprintf("whd_%d", i+1)
		d.EndpointID, d.EventID = pair[0], pair[1]
		d.Event = testEvent(pair[1], outbox.EventTransactionPosted)
		d.CreatedAt = deliveryBase.Add(time.Duration(i) * time.Second)
		if err := store.Enqueue(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	byEndpoint, _ := store.ListDeliveries(ctx, DeliveryFilter{EndpointID: "checkout"})
	if len(byEndpoint) != 2 || byEndpoint[0].EventID != "evt_1" || byEndpoint[1].EventID != "evt_2" {
		t.Fatalf("log by endpoint = %+v", byEndpoint)
	}
	byEvent, _ := store.ListDeliveries(ctx, DeliveryFilter{EventID: "evt_1"})
	if len(byEvent) != 2 {
		t.Fatalf("log by event = %d deliveries, want 2", len(byEvent))
	}
	byStatus, _ := store.ListDeliveries(ctx, DeliveryFilter{Status: StatusDelivered})
	if len(byStatus) != 0 {
		t.Fatalf("log by status = %d, want 0 delivered", len(byStatus))
	}
	all, _ := store.ListDeliveries(ctx, DeliveryFilter{})
	if len(all) != 3 {
		t.Fatalf("full log = %d, want 3", len(all))
	}
}

// Concurrent claimants must partition the due pool, never share a
// delivery: that is the property that lets several dispatchers run
// against one store.
func TestMemoryStoreConcurrentClaimsPartition(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	if _, err := store.RegisterEndpoint(ctx, validEndpoint()); err != nil {
		t.Fatal(err)
	}
	const total = 64
	for i := 0; i < total; i++ {
		eventID := fmt.Sprintf("evt_%d", i)
		d := pendingDelivery()
		d.ID = fmt.Sprintf("whd_%d", i)
		d.EventID = eventID
		d.Event = testEvent(eventID, outbox.EventTransactionPosted)
		if err := store.Enqueue(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	claimedIDs := make(map[string]int)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				claimed, err := store.ClaimDue(ctx, deliveryBase, 4)
				if err != nil || len(claimed) == 0 {
					return
				}
				mu.Lock()
				for _, d := range claimed {
					claimedIDs[d.ID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(claimedIDs) != total {
		t.Fatalf("claimed %d distinct deliveries, want %d", len(claimedIDs), total)
	}
	for id, n := range claimedIDs {
		if n != 1 {
			t.Fatalf("delivery %s claimed %d times", id, n)
		}
	}
}
