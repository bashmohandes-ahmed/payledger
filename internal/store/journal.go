// Package store provides durable persistence for the ledger: an append-only
// journal file, the same write-ahead-log idea databases use internally,
// kept deliberately small until Postgres arrives (see docs/adr/0001).
//
// On-disk format: one JSON envelope per line,
//
//	{"v":1,"crc":3054198966,"data":{ ...record... }}
//
// where crc is CRC-32 (IEEE) of the exact bytes of "data". Newline-delimited
// JSON is not the most compact format, but a human can inspect the journal
// with grep during an incident, and that is worth more at this stage than
// the bytes saved by a binary encoding.
//
// Durability contract: Append returns only after the record is written and
// fsynced, so anything the ledger acknowledged survives a process crash or
// power loss (assuming the storage stack honours fsync). A crash mid-write
// leaves a torn final line; Replay stops at the first incomplete or
// corrupt record and reports it instead of guessing.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Record types written to the journal.
const (
	RecordAccountOpened     = "account_opened"
	RecordTransactionPosted = "transaction_posted"
	// Hold lifecycle (Day 5). Each transition is one record, so a
	// crash can never leave a capture's money movement journaled
	// without the hold settling, or vice versa.
	RecordHoldReserved = "hold_reserved"
	RecordHoldCaptured = "hold_captured"
	RecordHoldReleased = "hold_released"
	RecordHoldExpired  = "hold_expired"
	// TransactionReversed (Day 6): one record carries the reversal
	// link (reversal -> original), the reversing transaction and its
	// balanced entries, so recovery restores the link, the money
	// movement and the cumulative refunded total atomically — never
	// a refund whose cap accounting was lost.
	RecordTransactionReversed = "transaction_reversed"
	// TransactionWithFee (Day 9): one record carries the fee charge,
	// the rule snapshot it was charged under and the balanced
	// entries (payer debited principal+fee, payee credited
	// principal, fee account credited the fee as its own entry), so
	// recovery restores the charge and the money movement
	// atomically — and can recompute the fee from the rule to prove
	// the journal was not tampered with.
	RecordTransactionWithFee = "transaction_with_fee"
	// TransactionWithFX (Day 10): one record carries the FX
	// conversion, the quote snapshot (rate as exact
	// numerator/denominator) and both balanced legs (from-
	// currency entries in Entries, to-currency entries in
	// ToEntries), so recovery restores the conversion and both
	// money movements atomically — and can recompute the
	// converted amount from the rate to prove the journal was
	// not tampered with.
	RecordTransactionWithFX = "transaction_with_fx"
)

var (
	// ErrNotReplayed is returned by Append on a non-empty journal that has
	// not been replayed yet. Appending blind could place new records after
	// a torn tail, where the next replay would never reach them.
	ErrNotReplayed = errors.New("journal must be replayed before appending")
	// ErrTornTail is returned by Append while a corrupt tail is still
	// present; call Truncate with the ReplayResult's ValidBytes first.
	ErrTornTail = errors.New("journal has a torn tail; truncate it before appending")
	ErrClosed   = errors.New("journal is closed")
)

// Entry mirrors ledger.Entry. It is redeclared here so store does not import
// ledger (ledger imports store for persistence; the reverse would cycle).
type Entry struct {
	Account string `json:"account"`
	Amount  int64  `json:"amount"` // minor units
}

// Record is a single journal entry. Fields are used per Type:
// account_opened uses AccountID+Currency, transaction_posted uses
// TxID+IdempotencyKey+Currency+Entries. Hold records use HoldID,
// AccountID (the reserved-from account), DestinationID, Amount
// (reserved amount, or captured amount for hold_captured),
// IdempotencyKey (reserve key, or capture key for hold_captured),
// ExpiresAt (hold_reserved only) and, for hold_captured, TxID plus
// the balanced Entries the capture posted — one record carries both
// the state transition and the money movement, atomically.
// transaction_reversed uses ReversalID, OriginalTxID, TxID (the
// reversing transaction), IdempotencyKey (the client's reversal
// key), Currency, Amount (the resolved refund amount), Reason,
// FullRemaining (the client asked for "all that remains" rather
// than naming an amount) and the reversing Entries.
// transaction_with_fee uses FeeChargeID, AccountID (the payer),
// DestinationID (the payee), FeeAccountID, TxID, IdempotencyKey
// (the client's fee key), Currency, Amount (the principal),
// FeeAmount (the charged fee), FeeRule (the rule snapshot) and the
// balanced Entries. transaction_with_fx uses FXConversionID,
// AccountID (payer), DestinationID (payee), ClearingFromID,
// ClearingToID, TxID (from leg), SecondTxID (to leg),
// IdempotencyKey (the client's FX key), Currency (from),
// ToCurrency, Amount (from amount), ConvertedAmount,
// QuoteID, QuoteSource, RateNumerator, RateDenominator,
// Rounding, QuoteIssuedAt, QuoteExpiresAt, Entries (from
// leg) and ToEntries (to leg).
type Record struct {
	Type            string     `json:"type"`
	AccountID       string     `json:"account_id,omitempty"`
	DestinationID   string     `json:"destination_id,omitempty"`
	HoldID          string     `json:"hold_id,omitempty"`
	ReversalID      string     `json:"reversal_id,omitempty"`
	OriginalTxID    string     `json:"original_tx_id,omitempty"`
	FeeChargeID     string     `json:"fee_charge_id,omitempty"`
	FeeAccountID    string     `json:"fee_account_id,omitempty"`
	TxID            string     `json:"tx_id,omitempty"`
	IdempotencyKey  string     `json:"idempotency_key,omitempty"`
	Currency        string     `json:"currency,omitempty"`
	Amount          int64      `json:"amount_minor,omitempty"`
	FeeAmount       int64      `json:"fee_amount_minor,omitempty"`
	FeeRule         *FeeRule   `json:"fee_rule,omitempty"`
	FXConversionID  string     `json:"fx_conversion_id,omitempty"`
	ClearingFromID  string     `json:"clearing_from_id,omitempty"`
	ClearingToID    string     `json:"clearing_to_id,omitempty"`
	SecondTxID      string     `json:"second_tx_id,omitempty"`
	ToCurrency      string     `json:"to_currency,omitempty"`
	ConvertedAmount int64      `json:"converted_amount_minor,omitempty"`
	QuoteID         string     `json:"quote_id,omitempty"`
	QuoteSource     string     `json:"quote_source,omitempty"`
	RateNumerator   string     `json:"rate_numerator,omitempty"`
	RateDenominator string     `json:"rate_denominator,omitempty"`
	Rounding        string     `json:"rounding,omitempty"`
	QuoteIssuedAt   *time.Time `json:"quote_issued_at,omitempty"`
	QuoteExpiresAt  *time.Time `json:"quote_expires_at,omitempty"`
	ToEntries       []Entry    `json:"to_entries,omitempty"`
	Entries         []Entry    `json:"entries,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	FullRemaining   bool       `json:"full_remaining,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	Timestamp       time.Time  `json:"timestamp"`
}

// FeeRule mirrors ledger.FeeRule (minus Currency, which the record
// already carries), redeclared here for the same import-cycle
// reason as Entry. It is the rule snapshot a fee was charged
// under, kept so recovery can recompute the fee and an auditor can
// see exactly which schedule produced the number.
type FeeRule struct {
	BasisPoints int64  `json:"basis_points,omitempty"`
	FixedMinor  int64  `json:"fixed_minor,omitempty"`
	MinMinor    int64  `json:"min_minor,omitempty"`
	MaxMinor    int64  `json:"max_minor,omitempty"`
	Rounding    string `json:"rounding,omitempty"`
}

// envelope is the on-disk wrapper. Data stays raw so the CRC covers the
// exact bytes that were written, independent of how Go would re-marshal
// the record today.
type envelope struct {
	Version int             `json:"v"`
	CRC     uint32          `json:"crc"`
	Data    json.RawMessage `json:"data"`
}

// ReplayResult summarises a Replay pass.
type ReplayResult struct {
	Applied int
	// Truncated is true when replay stopped at an incomplete or corrupt
	// record (a torn tail from a crash mid-write, or corruption). Records
	// after that point were not applied: once the chain breaks, later
	// bytes cannot be trusted to be complete either.
	Truncated bool
	// ValidBytes is the file offset just past the last valid record.
	// Truncate(ValidBytes) removes a torn tail so appending can resume.
	ValidBytes int64
}

// Journal is an append-only record file. Safe for concurrent use; appends
// are serialised so lines never interleave.
type Journal struct {
	mu     sync.Mutex
	path   string
	f      *os.File
	closed bool

	// needsReplay is set when Open finds a non-empty file. tailTruncated
	// and validBytes are set by Replay when it stops early.
	needsReplay   bool
	tailTruncated bool
	validBytes    int64
}

// Open creates the journal file (and its parent directories) if needed and
// opens it for appending. It does not replay: call Replay before Append on
// an existing file — Append enforces this.
func Open(path string) (*Journal, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create journal directory: %w", err)
	}
	_, statErr := os.Stat(path)
	isNew := errors.Is(statErr, os.ErrNotExist)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open journal: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat journal: %w", err)
	}
	if isNew {
		// Fsync the directory so the file's existence itself is durable;
		// otherwise a crash could lose the directory entry even though
		// every record inside was fsynced.
		if err := syncDir(dir); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return &Journal{path: path, f: f, needsReplay: info.Size() > 0}, nil
}

// Append writes one record and fsyncs before returning. That fsync is the
// durability boundary: slower than buffering, but a payment ledger must
// never acknowledge money movement it could then forget.
func (j *Journal) Append(rec Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return ErrClosed
	}
	if j.needsReplay {
		return ErrNotReplayed
	}
	if j.tailTruncated {
		return ErrTornTail
	}
	if rec.Type == "" {
		return errors.New("journal record has no type")
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal journal record: %w", err)
	}
	line, err := json.Marshal(envelope{Version: 1, CRC: crc32.ChecksumIEEE(data), Data: data})
	if err != nil {
		return fmt.Errorf("marshal journal envelope: %w", err)
	}
	line = append(line, '\n')
	// One Write call for the whole line: a crash can still tear it, but
	// never interleave half of one record with half of another.
	if _, err := j.f.Write(line); err != nil {
		return fmt.Errorf("write journal record: %w", err)
	}
	if err := j.f.Sync(); err != nil {
		return fmt.Errorf("fsync journal: %w", err)
	}
	return nil
}

// Replay reads records in file order and hands each to fn. It stops cleanly
// at the first incomplete line (no trailing newline: the writer crashed
// before finishing) or corrupt record (bad JSON or CRC mismatch), reporting
// Truncated instead of failing — that tail was never acknowledged, so
// discarding it is correct. An error from fn aborts replay and is returned.
func (j *Journal) Replay(fn func(Record) error) (ReplayResult, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return ReplayResult{}, ErrClosed
	}
	// Read through a separate handle: the append handle is O_APPEND, and a
	// plain sequential reader keeps offsets easy to track.
	r, err := os.Open(j.path)
	if err != nil {
		return ReplayResult{}, fmt.Errorf("open journal for replay: %w", err)
	}
	defer r.Close()

	var res ReplayResult
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(bytes.TrimSpace(line)) > 0 {
				// Bytes with no terminating newline: torn final write.
				res.Truncated = true
			}
			break
		}
		if err != nil {
			return res, fmt.Errorf("read journal: %w", err)
		}
		rec, ok := decodeLine(line)
		if !ok {
			res.Truncated = true
			break
		}
		if err := fn(rec); err != nil {
			return res, fmt.Errorf("apply journal record %d (%s): %w", res.Applied+1, rec.Type, err)
		}
		res.Applied++
		res.ValidBytes += int64(len(line))
	}

	j.needsReplay = false
	j.tailTruncated = res.Truncated
	j.validBytes = res.ValidBytes
	return res, nil
}

// Truncate cuts the file back to validBytes, discarding a torn tail found
// by Replay, and fsyncs so the truncation itself is durable before new
// records are appended after it.
func (j *Journal) Truncate(validBytes int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return ErrClosed
	}
	if err := j.f.Truncate(validBytes); err != nil {
		return fmt.Errorf("truncate journal: %w", err)
	}
	if err := j.f.Sync(); err != nil {
		return fmt.Errorf("fsync journal after truncate: %w", err)
	}
	j.tailTruncated = false
	j.needsReplay = false
	j.validBytes = validBytes
	return nil
}

// Close flushes nothing extra (every Append already fsynced) and releases
// the file handle.
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	return j.f.Close()
}

func decodeLine(line []byte) (Record, bool) {
	var env envelope
	if err := json.Unmarshal(bytes.TrimSpace(line), &env); err != nil {
		return Record{}, false
	}
	if env.Version != 1 || crc32.ChecksumIEEE(env.Data) != env.CRC {
		return Record{}, false
	}
	var rec Record
	if err := json.Unmarshal(env.Data, &rec); err != nil || rec.Type == "" {
		return Record{}, false
	}
	return rec, true
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open journal directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync journal directory: %w", err)
	}
	return nil
}
