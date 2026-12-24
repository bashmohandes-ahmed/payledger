// Command payledger-outbox-relay delivers transactional-outbox
// events (Day 4, docs/outbox.md) from Postgres to a consumer.
//
// The outbox only exists in Postgres mode, so this tool requires
// PAYLEDGER_DATABASE_URL and refuses to start without it — in journal
// or in-memory mode there is no outbox to relay, and starting an idle
// process that delivers nothing would be a lie by omission. Like the
// server, it checks the schema is migrated and never migrates itself.
//
// Modes:
//
//	payledger-outbox-relay                 relay forever (log publisher)
//	payledger-outbox-relay -publisher http -url https://consumer/events
//	payledger-outbox-relay -once           one claim batch, then exit
//	payledger-outbox-relay -stats          print backlog snapshot, exit
//	payledger-outbox-relay -dead-letters   list dead letters, exit
//	payledger-outbox-relay -requeue evt_…  requeue one dead letter, exit
//
// Many relays may run at once (claims use FOR UPDATE SKIP LOCKED with
// leases); give each a distinct -owner, default hostname-pid.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
	"github.com/bashmohandes-ahmed/payledger/internal/pgstore"
)

type options struct {
	publisher   string
	url         string
	owner       string
	batch       int
	poll        time.Duration
	lease       time.Duration
	timeout     time.Duration
	maxAttempts int
	backoffBase time.Duration
	backoffMax  time.Duration
	once        bool
	stats       bool
	deadLetters bool
	requeue     string
	databaseURL string
	driver      string
}

func parseOptions(args []string, getenv func(string) string) (options, error) {
	var o options
	fs := flag.NewFlagSet("payledger-outbox-relay", flag.ContinueOnError)
	fs.StringVar(&o.publisher, "publisher", "log", "publisher: log or http")
	fs.StringVar(&o.url, "url", "", "consumer endpoint (required for -publisher http)")
	fs.StringVar(&o.owner, "owner", "", "lease owner identity (default hostname-pid)")
	fs.IntVar(&o.batch, "batch", 50, "events claimed per poll")
	fs.DurationVar(&o.poll, "poll", time.Second, "idle poll interval")
	fs.DurationVar(&o.lease, "lease", 30*time.Second, "claim lease duration")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Second, "per-event publish timeout")
	fs.IntVar(&o.maxAttempts, "max-attempts", 8, "failed attempts before dead-lettering")
	fs.DurationVar(&o.backoffBase, "backoff-base", time.Second, "first retry delay")
	fs.DurationVar(&o.backoffMax, "backoff-max", 5*time.Minute, "retry delay cap")
	fs.BoolVar(&o.once, "once", false, "deliver one batch and exit")
	fs.BoolVar(&o.stats, "stats", false, "print outbox stats and exit")
	fs.BoolVar(&o.deadLetters, "dead-letters", false, "list dead-lettered events and exit")
	fs.StringVar(&o.requeue, "requeue", "", "requeue this dead-lettered event id and exit")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	o.databaseURL = getenv("PAYLEDGER_DATABASE_URL")
	o.driver = getenv("PAYLEDGER_DATABASE_DRIVER")
	if o.driver == "" {
		o.driver = "pgx"
	}
	if o.owner == "" {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "relay"
		}
		o.owner = fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	return o, o.validate()
}

func (o options) validate() error {
	if o.databaseURL == "" {
		return errors.New("PAYLEDGER_DATABASE_URL is not set: the outbox exists only in Postgres mode (journal/in-memory mode has no outbox to relay; see docs/outbox.md)")
	}
	switch o.publisher {
	case "log":
	case "http":
		if err := (&outbox.HTTPPublisher{URL: o.url}).Validate(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown publisher %q (want log or http)", o.publisher)
	}
	modes := 0
	for _, on := range []bool{o.once, o.stats, o.deadLetters, o.requeue != ""} {
		if on {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("-once, -stats, -dead-letters and -requeue are mutually exclusive")
	}
	if o.batch <= 0 || o.maxAttempts <= 0 {
		return errors.New("-batch and -max-attempts must be positive")
	}
	if o.lease < o.timeout {
		return fmt.Errorf("-lease %s is shorter than -timeout %s", o.lease, o.timeout)
	}
	if o.backoffBase <= 0 || o.backoffMax < o.backoffBase {
		return errors.New("-backoff-max must be at least -backoff-base, both positive")
	}
	return nil
}

func (o options) buildPublisher() outbox.Publisher {
	if o.publisher == "http" {
		return &outbox.HTTPPublisher{URL: o.url}
	}
	return &outbox.LogPublisher{W: os.Stdout}
}

func main() {
	if err := run(os.Args[1:], os.Getenv); err != nil {
		log.Fatalf("payledger-outbox-relay: %v", err)
	}
}

func run(args []string, getenv func(string) string) error {
	o, err := parseOptions(args, getenv)
	if err != nil {
		return err
	}
	db, err := pgstore.OpenDB(o.driver, o.databaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	store := pgstore.New(db)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = store.CheckMigrated(checkCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("schema not ready (run payledger-migrate first): %w", err)
	}

	switch {
	case o.stats:
		return printStats(ctx, store)
	case o.deadLetters:
		return printDeadLetters(ctx, store)
	case o.requeue != "":
		if err := store.RequeueDeadLetter(ctx, o.requeue, time.Now().UTC()); err != nil {
			return err
		}
		fmt.Printf("requeued %s\n", o.requeue)
		return nil
	}

	relay, err := outbox.NewRelay(store, o.buildPublisher(), outbox.Config{
		Owner: o.owner, BatchSize: o.batch, PollInterval: o.poll,
		LeaseDuration: o.lease, PublishTimeout: o.timeout,
		MaxAttempts: o.maxAttempts,
		Backoff:     outbox.Backoff{Base: o.backoffBase, Max: o.backoffMax, Jitter: 0.2},
	}, log.Default())
	if err != nil {
		return err
	}

	if o.once {
		res, err := relay.PollOnce(ctx)
		fmt.Printf("claimed=%d published=%d failed=%d dead_lettered=%d lease_lost=%d\n",
			res.Claimed, res.Published, res.Failed, res.DeadLettered, res.LeaseLost)
		return err
	}
	log.Printf("payledger-outbox-relay owner=%s publisher=%s batch=%d", o.owner, o.publisher, o.batch)
	return relay.Run(ctx)
}

func printStats(ctx context.Context, store *pgstore.Store) error {
	st, err := store.OutboxStats(ctx, time.Now().UTC())
	if err != nil {
		return err
	}
	oldest := "-"
	if st.OldestPending != nil {
		oldest = st.OldestPending.Format(time.RFC3339)
	}
	fmt.Printf("pending=%d leased=%d published=%d dead_lettered=%d oldest_pending=%s\n",
		st.Pending, st.Leased, st.Published, st.DeadLettered, oldest)
	return nil
}

func printDeadLetters(ctx context.Context, store *pgstore.Store) error {
	events, err := store.DeadLetters(ctx, 50)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	for _, ev := range events {
		if err := enc.Encode(ev); err != nil {
			return err
		}
	}
	if len(events) == 0 {
		fmt.Println("no dead-lettered events")
	}
	return nil
}
