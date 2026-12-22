package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func accountRecord(id string) Record {
	return Record{
		Type:      RecordAccountOpened,
		AccountID: id,
		Currency:  "EUR",
		Timestamp: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}
}

func txRecord(id, key string) Record {
	return Record{
		Type:           RecordTransactionPosted,
		TxID:           id,
		IdempotencyKey: key,
		Currency:       "EUR",
		Entries:        []Entry{{Account: "alice", Amount: -2500}, {Account: "bob", Amount: 2500}},
		Timestamp:      time.Date(2026, 12, 22, 10, 1, 0, 0, time.UTC),
	}
}

func replayAll(t *testing.T, j *Journal) ([]Record, ReplayResult) {
	t.Helper()
	var got []Record
	res, err := j.Replay(func(rec Record) error {
		got = append(got, rec)
		return nil
	})
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return got, res
}

func TestAppendReplayRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "payledger.journal")
	j, err := Open(path) // parent dirs are created
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	want := []Record{accountRecord("alice"), accountRecord("bob"), txRecord("tx_000001", "pay-123")}
	for _, rec := range want {
		if err := j.Append(rec); err != nil {
			t.Fatalf("Append(%s): %v", rec.Type, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen as a restarted process would.
	j2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer j2.Close()
	got, res := replayAll(t, j2)
	if res.Applied != len(want) || res.Truncated {
		t.Fatalf("replay result = %+v, want %d applied, not truncated", res, len(want))
	}
	for i := range want {
		if got[i].Type != want[i].Type || got[i].AccountID != want[i].AccountID ||
			got[i].TxID != want[i].TxID || got[i].IdempotencyKey != want[i].IdempotencyKey ||
			!got[i].Timestamp.Equal(want[i].Timestamp) {
			t.Errorf("record %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if len(got[2].Entries) != 2 || got[2].Entries[1].Amount != 2500 {
		t.Errorf("entries did not round-trip: %+v", got[2].Entries)
	}
}

func TestAppendBeforeReplayRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Append(accountRecord("alice")); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()

	j2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	if err := j2.Append(accountRecord("bob")); !errors.Is(err, ErrNotReplayed) {
		t.Fatalf("Append before Replay err = %v, want ErrNotReplayed", err)
	}
	replayAll(t, j2)
	if err := j2.Append(accountRecord("bob")); err != nil {
		t.Fatalf("Append after Replay: %v", err)
	}
}

// A crash mid-write leaves a partial final line. Replay must apply the
// complete records, report the torn tail, and — after Truncate — allow
// appending to resume where the valid records end.
func TestTornTailTolerated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = j.Append(accountRecord("alice"))
	_ = j.Append(accountRecord("bob"))
	_ = j.Close()

	// Simulate the torn write: half a record, no newline.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"crc":123,"data":{"type":"account_open`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	j2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	got, res := replayAll(t, j2)
	if res.Applied != 2 || !res.Truncated || len(got) != 2 {
		t.Fatalf("replay = %+v (%d records), want 2 applied, truncated", res, len(got))
	}
	if err := j2.Append(accountRecord("carol")); !errors.Is(err, ErrTornTail) {
		t.Fatalf("Append with torn tail err = %v, want ErrTornTail", err)
	}
	if err := j2.Truncate(res.ValidBytes); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	if err := j2.Append(accountRecord("carol")); err != nil {
		t.Fatalf("Append after Truncate: %v", err)
	}

	got, res = replayAll(t, j2)
	if res.Applied != 3 || res.Truncated || got[2].AccountID != "carol" {
		t.Fatalf("replay after truncate+append = %+v, records %+v", res, got)
	}
}

// Corrupting a record's payload must stop replay at that record: the CRC
// catches it, and nothing after the break is applied.
func TestCRCCorruptionStopsReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = j.Append(accountRecord("alice"))
	_ = j.Append(txRecord("tx_000001", "pay-123"))
	_ = j.Append(accountRecord("carol"))
	_ = j.Close()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Flip an amount inside the second record without fixing its CRC.
	corrupt := strings.Replace(string(raw), `"amount":-2500`, `"amount":-9999`, 1)
	if corrupt == string(raw) {
		t.Fatal("test setup: amount not found in journal")
	}
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}

	j2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	got, res := replayAll(t, j2)
	if res.Applied != 1 || !res.Truncated || len(got) != 1 || got[0].AccountID != "alice" {
		t.Fatalf("replay = %+v, records %+v; want only alice applied", res, got)
	}
}

func TestReplayEmptyJournal(t *testing.T) {
	j, err := Open(filepath.Join(t.TempDir(), "payledger.journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	got, res := replayAll(t, j)
	if res.Applied != 0 || res.Truncated || len(got) != 0 {
		t.Fatalf("empty replay = %+v", res)
	}
	// And appending to the fresh journal needs no replay first.
	if err := j.Append(accountRecord("alice")); err != nil {
		t.Fatalf("Append to fresh journal: %v", err)
	}
}

func TestReplayCallbackErrorAborts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payledger.journal")
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	_ = j.Append(accountRecord("alice"))
	_ = j.Append(accountRecord("bob"))

	boom := errors.New("boom")
	res, err := j.Replay(func(rec Record) error {
		if rec.AccountID == "bob" {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Replay err = %v, want wrapped boom", err)
	}
	if res.Applied != 1 {
		t.Fatalf("applied = %d, want 1", res.Applied)
	}
}
