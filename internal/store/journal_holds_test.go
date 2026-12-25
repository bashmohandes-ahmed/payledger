package store

import (
	"path/filepath"
	"testing"
	"time"
)

// Hold records round-trip through the journal with every field the
// ledger's recovery needs: destination, amount, expiry, capture
// transaction and its balanced entries.
func TestJournalHoldRecordsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	expires := at.Add(24 * time.Hour)
	records := []Record{
		{Type: RecordHoldReserved, HoldID: "hold_000001", AccountID: "alice",
			DestinationID: "bob", IdempotencyKey: "auth-1", Currency: "EUR",
			Amount: 4000, ExpiresAt: &expires, Timestamp: at},
		{Type: RecordHoldCaptured, HoldID: "hold_000001", AccountID: "alice",
			DestinationID: "bob", TxID: "tx_000002", IdempotencyKey: "cap-1",
			Currency: "EUR", Amount: 1500, Timestamp: at.Add(time.Hour),
			Entries: []Entry{{Account: "alice", Amount: -1500}, {Account: "bob", Amount: 1500}}},
		{Type: RecordHoldReleased, HoldID: "hold_000002", AccountID: "alice",
			DestinationID: "bob", Currency: "EUR", Amount: 500, Timestamp: at},
		{Type: RecordHoldExpired, HoldID: "hold_000003", AccountID: "alice",
			DestinationID: "bob", Currency: "EUR", Amount: 700, Timestamp: at},
	}
	for _, rec := range records {
		if err := j.Append(rec); err != nil {
			t.Fatalf("Append %s: %v", rec.Type, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	var got []Record
	res, err := j2.Replay(func(rec Record) error {
		got = append(got, rec)
		return nil
	})
	if err != nil || res.Applied != 4 || res.Truncated {
		t.Fatalf("Replay = %+v, %v", res, err)
	}
	if got[0].DestinationID != "bob" || got[0].Amount != 4000 ||
		got[0].ExpiresAt == nil || !got[0].ExpiresAt.Equal(expires) {
		t.Fatalf("reserved record = %+v", got[0])
	}
	if got[1].TxID != "tx_000002" || len(got[1].Entries) != 2 ||
		got[1].Entries[0].Amount != -1500 || got[1].IdempotencyKey != "cap-1" {
		t.Fatalf("captured record = %+v", got[1])
	}
	if got[2].Type != RecordHoldReleased || got[3].Type != RecordHoldExpired {
		t.Fatalf("settlement records = %s, %s", got[2].Type, got[3].Type)
	}
}
