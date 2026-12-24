package pgstore

import (
	"strings"
	"testing"
)

// The claim query's shape is the concurrency guarantee; pin its
// load-bearing clauses the same way migrations_test pins the schema.
func TestClaimQuerySemantics(t *testing.T) {
	for _, want := range []string{
		"FOR UPDATE SKIP LOCKED",                   // concurrent relays partition, not contend
		"published_at IS NULL",                     // never redeliver settled events
		"dead_lettered_at IS NULL",                 // dead letters stay dead until requeued
		"available_at <= $3",                       // backoff is honoured
		"lease_until IS NULL OR lease_until <= $3", // expired leases reclaimable
		"ORDER BY seq",                             // oldest first
		"lease_owner = $1",                         // claim stamps ownership atomically
	} {
		if !strings.Contains(queryClaimOutboxEvents, want) {
			t.Errorf("claim query missing %q", want)
		}
	}
}

func TestSettleQueriesAreLeaseGuarded(t *testing.T) {
	for name, q := range map[string]string{
		"published": queryMarkOutboxPublished,
		"failed":    queryMarkOutboxFailed,
	} {
		if !strings.Contains(q, "lease_owner = $2") {
			t.Errorf("%s settle query is not lease-guarded", name)
		}
		if !strings.Contains(q, "published_at IS NULL") {
			t.Errorf("%s settle query could re-settle a published event", name)
		}
	}
	if !strings.Contains(queryMarkOutboxFailed, "attempts = attempts + 1") {
		t.Error("failed settle must increment attempts in the same statement")
	}
	if !strings.Contains(queryRequeueDeadLetter, "dead_lettered_at IS NOT NULL") {
		t.Error("requeue must only touch dead-lettered events")
	}
	if !strings.Contains(queryInsertOutboxEvent, "dedupe_key") {
		t.Error("enqueue must write the dedupe key")
	}
}
