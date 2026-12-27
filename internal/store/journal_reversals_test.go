package store

import (
	"path/filepath"
	"testing"
	"time"
)

// A transaction_reversed record round-trips through the journal
// with every field recovery needs: the link to the original, the
// reversing transaction, the resolved amount, reason,
// full-remaining flag and the balanced reversing entries.
func TestJournalReversalRecordRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	rec := Record{
		Type: RecordTransactionReversed, ReversalID: "rev_000001",
		OriginalTxID: "tx_000001", TxID: "tx_000002",
		IdempotencyKey: "refund-1", Currency: "EUR", Amount: 1500,
		Reason: "item returned", FullRemaining: true, Timestamp: at,
		Entries: []Entry{{Account: "bob", Amount: -1500}, {Account: "alice", Amount: 1500}},
	}
	if err := j.Append(rec); err != nil {
		t.Fatalf("Append: %v", err)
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
	if err != nil || res.Applied != 1 || res.Truncated {
		t.Fatalf("Replay = %+v, %v", res, err)
	}
	r := got[0]
	if r.Type != RecordTransactionReversed || r.ReversalID != "rev_000001" ||
		r.OriginalTxID != "tx_000001" || r.TxID != "tx_000002" ||
		r.IdempotencyKey != "refund-1" || r.Amount != 1500 ||
		r.Reason != "item returned" || !r.FullRemaining ||
		len(r.Entries) != 2 || r.Entries[0].Amount != -1500 ||
		!r.Timestamp.Equal(at) {
		t.Fatalf("reversal record = %+v", r)
	}
}
