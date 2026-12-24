package outbox

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Store is the relay's view of the outbox table. internal/pgstore
// implements it; the contract that matters:
//
//   - Claim leases up to limit due events to owner until leaseUntil,
//     skipping rows other relays hold (FOR UPDATE SKIP LOCKED), so
//     any number of relays can run without double-claiming.
//   - MarkPublished/MarkFailed only succeed for the lease owner;
//     otherwise they return ErrLeaseLost and change nothing.
type Store interface {
	Claim(ctx context.Context, owner string, limit int, now, leaseUntil time.Time) ([]Event, error)
	MarkPublished(ctx context.Context, id, owner string, at time.Time) error
	MarkFailed(ctx context.Context, id, owner string, cause error, nextAvailable time.Time, dead bool) error
}

// Logger is the slice of *log.Logger the relay needs.
type Logger interface {
	Printf(format string, args ...any)
}

// Config tunes a Relay. Zero values get the defaults noted per field
// via withDefaults; Owner is required because leases need a name.
type Config struct {
	Owner          string        // lease identity, e.g. hostname-pid
	BatchSize      int           // events per claim (default 50)
	PollInterval   time.Duration // idle wait between claims (default 1s)
	LeaseDuration  time.Duration // claim lease (default 30s)
	PublishTimeout time.Duration // per-event publish deadline (default 10s)
	MaxAttempts    int           // failed attempts before dead-letter (default 8)
	Backoff        Backoff       // retry delay (default DefaultBackoff)
}

func (c Config) withDefaults() (Config, error) {
	if c.Owner == "" {
		return c, errors.New("outbox relay owner is empty")
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 50
	}
	if c.PollInterval <= 0 {
		c.PollInterval = time.Second
	}
	if c.LeaseDuration <= 0 {
		c.LeaseDuration = 30 * time.Second
	}
	if c.PublishTimeout <= 0 {
		c.PublishTimeout = 10 * time.Second
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 8
	}
	if c.Backoff.Base <= 0 && c.Backoff.Max <= 0 {
		c.Backoff = DefaultBackoff()
	}
	// A lease shorter than one publish timeout would let another
	// relay reclaim an event this one is still delivering. That is
	// safe (at-least-once) but wasteful; refuse the misconfiguration.
	if c.LeaseDuration < c.PublishTimeout {
		return c, fmt.Errorf("lease duration %s is shorter than publish timeout %s",
			c.LeaseDuration, c.PublishTimeout)
	}
	return c, nil
}

// Relay claims outbox events and publishes them. Safe to run many
// relays against one store; each needs a distinct Owner.
type Relay struct {
	store     Store
	publisher Publisher
	cfg       Config
	log       Logger
	now       func() time.Time
}

// NewRelay validates cfg and wires the relay. log may be nil.
func NewRelay(store Store, publisher Publisher, cfg Config, log Logger) (*Relay, error) {
	if store == nil {
		return nil, errors.New("outbox relay store is nil")
	}
	if publisher == nil {
		return nil, errors.New("outbox relay publisher is nil")
	}
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Relay{store: store, publisher: publisher, cfg: cfg, log: log, now: time.Now}, nil
}

// PollResult summarises one claim-and-deliver round.
type PollResult struct {
	Claimed      int
	Published    int
	Failed       int // failed attempt, retry scheduled
	DeadLettered int // failed attempt, attempts exhausted
	LeaseLost    int // settled by someone else / lease expired mid-flight
}

// PollOnce claims one batch and delivers it in seq order. A failed
// event never blocks the rest of the batch: it is rescheduled (or
// dead-lettered) and delivery continues, because one poison event
// must not stall every payment behind it. Per-event settle errors are
// joined into the returned error; the counts say what still landed.
func (r *Relay) PollOnce(ctx context.Context) (PollResult, error) {
	var res PollResult
	now := r.now().UTC()
	events, err := r.store.Claim(ctx, r.cfg.Owner, r.cfg.BatchSize, now, now.Add(r.cfg.LeaseDuration))
	if err != nil {
		return res, fmt.Errorf("claim outbox events: %w", err)
	}
	// Claim order is the store's business; delivery order is ours.
	// Seq order is insertion order, the closest thing to causal
	// order one relay can offer (concurrent relays can still
	// interleave — consumers key on aggregate + event ID, not on
	// global order; see ADR 0003).
	sort.Slice(events, func(i, j int) bool {
		if events[i].Seq != events[j].Seq {
			return events[i].Seq < events[j].Seq
		}
		return events[i].CreatedAt.Before(events[j].CreatedAt)
	})
	res.Claimed = len(events)

	var errs []error
	for _, ev := range events {
		if err := ctx.Err(); err != nil {
			// Shutdown mid-batch: unattempted events keep their
			// lease and become claimable when it expires. Nothing
			// is marked, so nothing is lost.
			errs = append(errs, err)
			break
		}
		r.deliver(ctx, ev, &res, &errs)
	}
	return res, errors.Join(errs...)
}

func (r *Relay) deliver(ctx context.Context, ev Event, res *PollResult, errs *[]error) {
	pubCtx, cancel := context.WithTimeout(ctx, r.cfg.PublishTimeout)
	err := r.publisher.Publish(pubCtx, ev)
	cancel()
	now := r.now().UTC()

	if err == nil {
		switch err := r.store.MarkPublished(ctx, ev.ID, r.cfg.Owner, now); {
		case err == nil:
			res.Published++
		case errors.Is(err, ErrLeaseLost):
			// Delivered, but another relay owns the row now and
			// will redeliver. Duplicate, not loss — by design.
			res.LeaseLost++
			r.logf("outbox: event %s delivered but lease lost; expect a duplicate", ev.ID)
		default:
			*errs = append(*errs, fmt.Errorf("mark event %s published: %w", ev.ID, err))
		}
		return
	}

	attempt := ev.Attempts + 1
	dead := attempt >= r.cfg.MaxAttempts
	next := now.Add(r.cfg.Backoff.Delay(attempt))
	switch merr := r.store.MarkFailed(ctx, ev.ID, r.cfg.Owner, err, next, dead); {
	case merr == nil && dead:
		res.DeadLettered++
		r.logf("outbox: event %s (%s) dead-lettered after %d attempts: %v", ev.ID, ev.Type, attempt, err)
	case merr == nil:
		res.Failed++
		r.logf("outbox: event %s (%s) attempt %d failed, retry at %s: %v",
			ev.ID, ev.Type, attempt, next.Format(time.RFC3339), err)
	case errors.Is(merr, ErrLeaseLost):
		res.LeaseLost++
	default:
		*errs = append(*errs, fmt.Errorf("mark event %s failed: %w", ev.ID, merr))
	}
}

// Run polls until ctx is cancelled, then returns nil. A full batch
// polls again immediately (there is likely more); an empty or failed
// poll waits PollInterval so an idle or broken store is not spun on.
// Poll errors are logged, not fatal: a relay that exits on a
// transient database blip delivers nothing until a human restarts it.
func (r *Relay) Run(ctx context.Context) error {
	for {
		res, err := r.PollOnce(ctx)
		if err != nil && ctx.Err() == nil {
			r.logf("outbox relay poll: %v", err)
		}
		if res.Claimed >= r.cfg.BatchSize && err == nil {
			continue
		}
		timer := time.NewTimer(r.cfg.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (r *Relay) logf(format string, args ...any) {
	if r.log != nil {
		r.log.Printf(format, args...)
	}
}
