package webhook

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Store is the dispatcher's view of endpoint registrations and the
// delivery log.
//
// The contract that matters:
//
//   - One delivery per (endpoint, event): Enqueue returns
//     ErrDuplicateDelivery for a second one, which is what makes
//     fan-out safely repeatable.
//   - ClaimDue hands each due delivery to exactly one caller until
//     RecordOutcome or ReleaseClaim settles the claim, so concurrent
//     dispatchers cannot attempt the same delivery at once.
//   - Everything returned is a copy; mutating it changes nothing.
//
// MemoryStore below is the only implementation today. Migration
// 0006 defines the Postgres tables for a durable implementation,
// but that wiring is not built yet — nothing here survives a
// process restart, and the docs say so rather than implying
// otherwise.
type Store interface {
	// RegisterEndpoint validates and stores the endpoint, generating
	// an ID and timestamps when the caller left them zero. A second
	// registration with the same ID is ErrEndpointExists: silently
	// overwriting a secret or URL would redirect deliveries without
	// an audit trail.
	RegisterEndpoint(ctx context.Context, e Endpoint) (Endpoint, error)
	// Endpoint returns one registration by ID (ErrEndpointNotFound).
	Endpoint(ctx context.Context, id string) (Endpoint, error)
	// ListEndpoints returns every registration, oldest first.
	ListEndpoints(ctx context.Context) ([]Endpoint, error)
	// SetEndpointEnabled pauses or resumes deliveries to an endpoint
	// without deleting its registration or delivery history.
	SetEndpointEnabled(ctx context.Context, id string, enabled bool) (Endpoint, error)
	// Enqueue adds a pending delivery to the log.
	Enqueue(ctx context.Context, d Delivery) error
	// ClaimDue returns up to limit deliveries due at now, earliest
	// due first, and marks them claimed by this caller.
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]Delivery, error)
	// RecordOutcome applies an attempt outcome and releases the claim.
	RecordOutcome(ctx context.Context, deliveryID string, o AttemptOutcome) (Delivery, error)
	// ReleaseClaim returns a claimed delivery to the due pool without
	// recording an attempt (shutdown mid-batch, context cancelled).
	ReleaseClaim(ctx context.Context, deliveryID string) error
	// ListDeliveries reads the delivery log, oldest first, filtered
	// by whichever fields of f are set.
	ListDeliveries(ctx context.Context, f DeliveryFilter) ([]Delivery, error)
}

// DeliveryFilter narrows ListDeliveries. Zero fields match
// everything, so DeliveryFilter{EndpointID: id} is "the log for this
// endpoint" and DeliveryFilter{EventID: id} is "everywhere this
// event was sent" — the two questions support actually asks.
type DeliveryFilter struct {
	EndpointID string
	EventID    string
	Status     Status
}

func (f DeliveryFilter) matches(d Delivery) bool {
	return (f.EndpointID == "" || d.EndpointID == f.EndpointID) &&
		(f.EventID == "" || d.EventID == f.EventID) &&
		(f.Status == "" || d.Status == f.Status)
}

// MemoryStore is a thread-safe in-memory Store. It is honest about
// what it is: registrations and the delivery log live in this
// process and are gone on restart. That is fine for development and
// tests, and not fine as the delivery record for real money — the
// Postgres tables exist (migration 0006) precisely so a durable
// store can replace this without changing the dispatcher.
type MemoryStore struct {
	mu         sync.Mutex
	now        func() time.Time
	endpoints  map[string]Endpoint
	deliveries map[string]*Delivery
	// byPair indexes (endpointID, eventID) -> deliveryID for the
	// one-delivery-per-pair rule.
	byPair map[[2]string]string
	// claimed holds delivery IDs handed out by ClaimDue and not yet
	// settled. In-memory claiming needs no lease expiry: if this
	// process dies, the whole store dies with it.
	claimed map[string]bool
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		now:        time.Now,
		endpoints:  make(map[string]Endpoint),
		deliveries: make(map[string]*Delivery),
		byPair:     make(map[[2]string]string),
		claimed:    make(map[string]bool),
	}
}

func (s *MemoryStore) RegisterEndpoint(ctx context.Context, e Endpoint) (Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return Endpoint{}, err
	}
	if e.ID == "" {
		id, err := NewEndpointID()
		if err != nil {
			return Endpoint{}, err
		}
		e.ID = id
	}
	if err := e.Validate(); err != nil {
		return Endpoint{}, err
	}
	now := s.now().UTC()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = now
	}
	if e.UpdatedAt.IsZero() {
		e.UpdatedAt = e.CreatedAt
	}
	e = e.normalised()

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.endpoints[e.ID]; exists {
		return Endpoint{}, fmt.Errorf("%w: %s", ErrEndpointExists, e.ID)
	}
	s.endpoints[e.ID] = e
	return e.clone(), nil
}

func (s *MemoryStore) Endpoint(ctx context.Context, id string) (Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return Endpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.endpoints[id]
	if !ok {
		return Endpoint{}, fmt.Errorf("%w: %s", ErrEndpointNotFound, id)
	}
	return e.clone(), nil
}

func (s *MemoryStore) ListEndpoints(ctx context.Context) ([]Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Endpoint, 0, len(s.endpoints))
	for _, e := range s.endpoints {
		out = append(out, e.clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *MemoryStore) SetEndpointEnabled(ctx context.Context, id string, enabled bool) (Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return Endpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.endpoints[id]
	if !ok {
		return Endpoint{}, fmt.Errorf("%w: %s", ErrEndpointNotFound, id)
	}
	e.Enabled = enabled
	e.UpdatedAt = s.now().UTC()
	s.endpoints[id] = e
	return e.clone(), nil
}

func (s *MemoryStore) Enqueue(ctx context.Context, d Delivery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.Validate(); err != nil {
		return err
	}
	if d.Status != StatusPending {
		// Deliveries enter the log as pending; anything else would
		// be writing history that never happened.
		return fmt.Errorf("webhook: enqueue requires pending delivery, got %s", d.Status)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.endpoints[d.EndpointID]; !ok {
		return fmt.Errorf("%w: %s", ErrEndpointNotFound, d.EndpointID)
	}
	if _, exists := s.deliveries[d.ID]; exists {
		return fmt.Errorf("%w: id %s", ErrDuplicateDelivery, d.ID)
	}
	pair := [2]string{d.EndpointID, d.EventID}
	if _, exists := s.byPair[pair]; exists {
		return fmt.Errorf("%w: endpoint %s event %s", ErrDuplicateDelivery, d.EndpointID, d.EventID)
	}
	stored := d.clone()
	if stored.UpdatedAt.IsZero() {
		stored.UpdatedAt = stored.CreatedAt
	}
	s.deliveries[d.ID] = &stored
	s.byPair[pair] = d.ID
	return nil
}

func (s *MemoryStore) ClaimDue(ctx context.Context, now time.Time, limit int) ([]Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []*Delivery
	for _, d := range s.deliveries {
		if d.Due(now) && !s.claimed[d.ID] {
			due = append(due, d)
		}
	}
	// Earliest due first, so a delivery that has been waiting
	// through several retries is not starved by fresh ones.
	sort.Slice(due, func(i, j int) bool {
		if !due[i].NextAttemptAt.Equal(due[j].NextAttemptAt) {
			return due[i].NextAttemptAt.Before(due[j].NextAttemptAt)
		}
		if !due[i].CreatedAt.Equal(due[j].CreatedAt) {
			return due[i].CreatedAt.Before(due[j].CreatedAt)
		}
		return due[i].ID < due[j].ID
	})
	if len(due) > limit {
		due = due[:limit]
	}
	out := make([]Delivery, 0, len(due))
	for _, d := range due {
		s.claimed[d.ID] = true
		out = append(out, d.clone())
	}
	return out, nil
}

func (s *MemoryStore) RecordOutcome(ctx context.Context, deliveryID string, o AttemptOutcome) (Delivery, error) {
	if err := ctx.Err(); err != nil {
		return Delivery{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[deliveryID]
	if !ok {
		return Delivery{}, fmt.Errorf("%w: %s", ErrDeliveryNotFound, deliveryID)
	}
	// The claim is released whether or not the outcome applies: a
	// settled delivery must not stay claimed forever, and a rejected
	// outcome is the dispatcher's bug to fix, not a reason to wedge
	// the delivery.
	delete(s.claimed, deliveryID)
	if err := d.applyOutcome(o); err != nil {
		return Delivery{}, err
	}
	return d.clone(), nil
}

func (s *MemoryStore) ReleaseClaim(ctx context.Context, deliveryID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.deliveries[deliveryID]; !ok {
		return fmt.Errorf("%w: %s", ErrDeliveryNotFound, deliveryID)
	}
	delete(s.claimed, deliveryID)
	return nil
}

func (s *MemoryStore) ListDeliveries(ctx context.Context, f DeliveryFilter) ([]Delivery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Delivery, 0, len(s.deliveries))
	for _, d := range s.deliveries {
		if f.matches(*d) {
			out = append(out, d.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
