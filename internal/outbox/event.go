// Package outbox is the transactional-outbox half of PayLedger:
// domain events that are written in the same database transaction as
// the ledger change they describe, then delivered by a relay process
// at least once. See docs/adr/0003-transactional-outbox.md.
//
// The package is storage-agnostic: internal/pgstore implements Store
// against Postgres, and tests drive the relay against a fake. The
// journal/in-memory ledger deliberately has no outbox — it is a
// single-process store with no relay, and pretending otherwise would
// promise deliveries nothing performs (docs/outbox.md says so).
package outbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// EventType names a kind of ledger fact. Values are part of the wire
// contract with consumers: never rename one, add a new type instead.
type EventType string

const (
	EventAccountOpened     EventType = "account_opened"
	EventTransactionPosted EventType = "transaction_posted"
)

// Aggregate types: what the event is about. A transaction_posted
// event aggregates on the transaction, not on each account, because
// the balanced set of entries is the fact consumers need atomically.
const (
	AggregateAccount     = "account"
	AggregateTransaction = "transaction"
)

// PayloadVersion is stamped into every payload so consumers can
// evolve. Bump only with a new payload shape, never silently.
const PayloadVersion = 1

var (
	// ErrLeaseLost means the relay tried to settle an event it no
	// longer owns (lease expired and another relay claimed it, or it
	// was already settled). The delivery may still have happened;
	// at-least-once semantics cover the duplicate.
	ErrLeaseLost = errors.New("outbox lease lost")
	// ErrEventNotFound is returned by operator actions on an unknown
	// (or not dead-lettered, for requeue) event id.
	ErrEventNotFound = errors.New("outbox event not found")
)

// Event is one outbox row. Payload is the versioned JSON document
// consumers receive inside the envelope (see MarshalEnvelope).
type Event struct {
	ID             string          `json:"id"`
	Seq            int64           `json:"seq,omitempty"`
	Type           EventType       `json:"type"`
	AggregateType  string          `json:"aggregate_type"`
	AggregateID    string          `json:"aggregate_id"`
	DedupeKey      string          `json:"-"`
	Payload        json.RawMessage `json:"payload"`
	CreatedAt      time.Time       `json:"created_at"`
	AvailableAt    time.Time       `json:"available_at"`
	Attempts       int             `json:"attempts"`
	LeaseOwner     string          `json:"-"`
	LeaseUntil     *time.Time      `json:"-"`
	PublishedAt    *time.Time      `json:"published_at,omitempty"`
	DeadLetteredAt *time.Time      `json:"dead_lettered_at,omitempty"`
	LastError      string          `json:"last_error,omitempty"`
}

// AccountOpenedPayload is the account_opened payload (version 1).
type AccountOpenedPayload struct {
	Version   int       `json:"version"`
	AccountID string    `json:"account_id"`
	Currency  string    `json:"currency"`
	OpenedAt  time.Time `json:"opened_at"`
}

// TransactionPostedPayload is the transaction_posted payload
// (version 1). Entries are the full balanced set in posted order,
// amounts in integer minor units — a consumer can rebuild balances
// from these events alone. The idempotency key is deliberately not
// included: it is a client retry token, not domain data, and
// broadcasting it would leak it to every consumer.
type TransactionPostedPayload struct {
	Version       int            `json:"version"`
	TransactionID string         `json:"transaction_id"`
	Currency      string         `json:"currency"`
	Entries       []ledger.Entry `json:"entries"`
	PostedAt      time.Time      `json:"posted_at"`
}

// NewAccountOpened builds the event for a freshly opened account.
// The dedupe key makes a second enqueue for the same account a
// constraint violation instead of a duplicate notification.
func NewAccountOpened(accountID, currency string, at time.Time) (Event, error) {
	payload, err := json.Marshal(AccountOpenedPayload{
		Version: PayloadVersion, AccountID: accountID, Currency: currency, OpenedAt: at,
	})
	if err != nil {
		return Event{}, fmt.Errorf("marshal account_opened payload: %w", err)
	}
	return newEvent(EventAccountOpened, AggregateAccount, accountID,
		"account_opened:"+accountID, payload, at)
}

// NewTransactionPosted builds the event for a committed posting.
// Callers enqueue it inside the posting transaction; a duplicate
// (idempotent retry) posting must not build or enqueue one at all.
func NewTransactionPosted(txID, currency string, entries []ledger.Entry, at time.Time) (Event, error) {
	payload, err := json.Marshal(TransactionPostedPayload{
		Version: PayloadVersion, TransactionID: txID, Currency: currency,
		Entries: append([]ledger.Entry(nil), entries...), PostedAt: at,
	})
	if err != nil {
		return Event{}, fmt.Errorf("marshal transaction_posted payload: %w", err)
	}
	return newEvent(EventTransactionPosted, AggregateTransaction, txID,
		"transaction_posted:"+txID, payload, at)
}

func newEvent(typ EventType, aggType, aggID, dedupe string, payload json.RawMessage, at time.Time) (Event, error) {
	id, err := NewEventID()
	if err != nil {
		return Event{}, err
	}
	ev := Event{
		ID: id, Type: typ, AggregateType: aggType, AggregateID: aggID,
		DedupeKey: dedupe, Payload: payload, CreatedAt: at, AvailableAt: at,
	}
	if err := ev.Validate(); err != nil {
		return Event{}, err
	}
	return ev, nil
}

// NewEventID returns "evt_" + 128 bits of hex. Consumers deduplicate
// on this ID, so it must be unique without coordination between
// posting instances — random, like transaction IDs.
func NewEventID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate outbox event id: %w", err)
	}
	return "evt_" + hex.EncodeToString(b[:]), nil
}

// Validate checks the fields the database also constrains, so a bad
// event fails in Go with a readable error instead of aborting the
// posting transaction at INSERT time.
func (e Event) Validate() error {
	switch {
	case e.ID == "":
		return errors.New("outbox event id is empty")
	case e.Type == "":
		return errors.New("outbox event type is empty")
	case e.AggregateType == "" || e.AggregateID == "":
		return errors.New("outbox event aggregate is empty")
	case e.DedupeKey == "":
		return errors.New("outbox event dedupe key is empty")
	case len(e.Payload) == 0 || !json.Valid(e.Payload):
		return errors.New("outbox event payload is not valid JSON")
	case e.CreatedAt.IsZero():
		return errors.New("outbox event created_at is zero")
	case e.Attempts < 0:
		return errors.New("outbox event attempts is negative")
	}
	return nil
}

// Envelope is what a Publisher delivers: event metadata around the
// payload, so consumers can route and deduplicate without parsing
// the payload first.
type Envelope struct {
	ID            string          `json:"id"`
	Seq           int64           `json:"seq,omitempty"`
	Type          EventType       `json:"type"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   string          `json:"aggregate_id"`
	CreatedAt     time.Time       `json:"created_at"`
	Attempt       int             `json:"attempt"` // 1-based delivery attempt
	Payload       json.RawMessage `json:"payload"`
}

// MarshalEnvelope renders ev for delivery on its next attempt.
func MarshalEnvelope(ev Event) ([]byte, error) {
	if err := ev.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{
		ID: ev.ID, Seq: ev.Seq, Type: ev.Type,
		AggregateType: ev.AggregateType, AggregateID: ev.AggregateID,
		CreatedAt: ev.CreatedAt, Attempt: ev.Attempts + 1, Payload: ev.Payload,
	})
}
