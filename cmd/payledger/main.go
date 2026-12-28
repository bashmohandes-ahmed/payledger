package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/apimiddleware"
	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/pgstore"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

// ledgerService is the slice of ledger behaviour the HTTP API needs.
// Two implementations sit behind it with identical domain semantics
// and errors: the journal-backed in-memory ledger (default) and the
// Postgres store (PAYLEDGER_DATABASE_URL). Handlers do not know or
// care which one is serving.
type ledgerService interface {
	OpenAccount(ctx context.Context, id, currency string) error
	Post(ctx context.Context, key, currency string, entries []ledger.Entry) (txID string, duplicate bool, err error)
	Balance(ctx context.Context, account string) (int64, error)
	Balances(ctx context.Context, account string) (ledger.AccountBalances, error)
	ReserveHold(ctx context.Context, req ledger.ReserveHoldRequest) (ledger.Hold, bool, error)
	CaptureHold(ctx context.Context, holdID, captureKey string, amount int64) (ledger.Hold, string, bool, error)
	ReleaseHold(ctx context.Context, holdID string) (ledger.Hold, bool, error)
	GetHold(ctx context.Context, holdID string) (ledger.Hold, error)
	ReverseTransaction(ctx context.Context, req ledger.ReverseTransactionRequest) (ledger.ReversalView, bool, error)
	GetReversal(ctx context.Context, reversalID string) (ledger.ReversalView, error)
	GetTransaction(ctx context.Context, txID string) (ledger.TransactionView, error)
}

// journalService adapts *ledger.Ledger; the context is unused because
// journal writes are local fsyncs, not cancellable network calls.
type journalService struct{ l *ledger.Ledger }

func (j journalService) OpenAccount(_ context.Context, id, currency string) error {
	return j.l.OpenAccount(id, currency)
}
func (j journalService) Post(_ context.Context, key, currency string, entries []ledger.Entry) (string, bool, error) {
	return j.l.Post(key, currency, entries)
}
func (j journalService) Balance(_ context.Context, account string) (int64, error) {
	return j.l.Balance(account)
}
func (j journalService) Balances(_ context.Context, account string) (ledger.AccountBalances, error) {
	return j.l.Balances(account)
}
func (j journalService) ReserveHold(_ context.Context, req ledger.ReserveHoldRequest) (ledger.Hold, bool, error) {
	return j.l.ReserveHold(req)
}
func (j journalService) CaptureHold(_ context.Context, holdID, captureKey string, amount int64) (ledger.Hold, string, bool, error) {
	return j.l.CaptureHold(holdID, captureKey, amount)
}
func (j journalService) ReleaseHold(_ context.Context, holdID string) (ledger.Hold, bool, error) {
	return j.l.ReleaseHold(holdID)
}
func (j journalService) GetHold(_ context.Context, holdID string) (ledger.Hold, error) {
	return j.l.GetHold(holdID)
}
func (j journalService) ReverseTransaction(_ context.Context, req ledger.ReverseTransactionRequest) (ledger.ReversalView, bool, error) {
	return j.l.ReverseTransaction(req)
}
func (j journalService) GetReversal(_ context.Context, reversalID string) (ledger.ReversalView, error) {
	return j.l.GetReversal(reversalID)
}
func (j journalService) GetTransaction(_ context.Context, txID string) (ledger.TransactionView, error) {
	return j.l.GetTransaction(txID)
}

// pgService adapts *pgstore.Store, passing the request context
// through so a disconnected client cancels its database work.
type pgService struct{ s *pgstore.Store }

func (p pgService) OpenAccount(ctx context.Context, id, currency string) error {
	return p.s.OpenAccount(ctx, id, currency)
}
func (p pgService) Post(ctx context.Context, key, currency string, entries []ledger.Entry) (string, bool, error) {
	return p.s.Post(ctx, key, currency, entries)
}
func (p pgService) Balance(ctx context.Context, account string) (int64, error) {
	return p.s.Balance(ctx, account)
}
func (p pgService) Balances(ctx context.Context, account string) (ledger.AccountBalances, error) {
	return p.s.AccountBalances(ctx, account)
}
func (p pgService) ReserveHold(ctx context.Context, req ledger.ReserveHoldRequest) (ledger.Hold, bool, error) {
	return p.s.ReserveHold(ctx, req)
}
func (p pgService) CaptureHold(ctx context.Context, holdID, captureKey string, amount int64) (ledger.Hold, string, bool, error) {
	return p.s.CaptureHold(ctx, holdID, captureKey, amount)
}
func (p pgService) ReleaseHold(ctx context.Context, holdID string) (ledger.Hold, bool, error) {
	return p.s.ReleaseHold(ctx, holdID)
}
func (p pgService) GetHold(ctx context.Context, holdID string) (ledger.Hold, error) {
	return p.s.GetHold(ctx, holdID)
}
func (p pgService) ReverseTransaction(ctx context.Context, req ledger.ReverseTransactionRequest) (ledger.ReversalView, bool, error) {
	return p.s.ReverseTransaction(ctx, req)
}
func (p pgService) GetReversal(ctx context.Context, reversalID string) (ledger.ReversalView, error) {
	return p.s.GetReversal(ctx, reversalID)
}
func (p pgService) GetTransaction(ctx context.Context, txID string) (ledger.TransactionView, error) {
	return p.s.GetTransaction(ctx, txID)
}

func main() {
	// Hardening config first, before opening any store: with no
	// API keys and no explicit unauthenticated-dev opt-in, startup
	// is refused (fail-safe, see apimiddleware.LoadConfig), and
	// there is no point replaying a journal for a server that
	// must not serve.
	cfg, err := apimiddleware.LoadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("payledger: %v", err)
	}
	log.Printf("payledger %s", cfg.Summary())

	l, closeStore, err := openService(os.Getenv)
	if err != nil {
		log.Fatalf("payledger: %v", err)
	}
	defer closeStore()

	srv := &http.Server{
		Addr:    ":8080",
		Handler: newHandler(l, cfg),
		// Slow-loris and idle-connection bounds (Day 7 hardening).
		// Writes get longer than reads: a posting fsyncs or commits
		// before it answers, and that must not be cut off.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// Graceful shutdown: stop accepting new requests and let in-flight
	// ones finish. Every acknowledged write is already fsynced, so this
	// is about not dropping a response mid-flight, not about durability.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Println("payledger shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("payledger shutdown: %v", err)
		}
	}()

	log.Println("payledger listening on :8080")
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("payledger: %v", err)
	}
}

// newHandler assembles the served HTTP handler: the route mux
// behind the Day 7 hardening chain (request IDs, security
// headers, API-key auth, per-key rate limiting). Tests drive this
// exact assembly, not a parallel one.
func newHandler(l ledgerService, cfg apimiddleware.Config) http.Handler {
	return cfg.Wrap(newMux(l))
}

// openService picks the store from the environment:
//
//   - PAYLEDGER_DATABASE_URL set: Postgres (internal/pgstore). The
//     schema must already be migrated (payledger-migrate); the server
//     checks and refuses to start on a stale schema rather than
//     migrating as a side effect of starting. This needs a driver
//     compiled in (-tags pgxdriver, see docs/postgres.md); without
//     one, startup fails with instructions instead of silently
//     falling back to the journal and splitting the ledger in two.
//   - otherwise PAYLEDGER_JOURNAL, exactly as Day 2: unset means
//     ./payledger.journal (durable, the default), "off" means
//     in-memory, anything else is the journal path.
//
// getenv is injected so the selection logic is unit-testable.
func openService(getenv func(string) string) (ledgerService, func(), error) {
	if dsn := getenv("PAYLEDGER_DATABASE_URL"); dsn != "" {
		driver := getenv("PAYLEDGER_DATABASE_DRIVER")
		if driver == "" {
			driver = "pgx"
		}
		db, err := pgstore.OpenDB(driver, dsn)
		if err != nil {
			return nil, nil, err
		}
		pg := pgstore.New(db)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := pg.CheckMigrated(ctx); err != nil {
			_ = db.Close()
			return nil, nil, err
		}
		log.Println("payledger store: postgres (PAYLEDGER_DATABASE_URL)")
		return pgService{s: pg}, func() { _ = db.Close() }, nil
	}
	return openJournalService(getenv)
}

// openJournalService is the Day 2 default: replay the journal, then
// serve from memory with write-ahead logging. The replay summary is
// logged so an operator can see recovery actually happened.
func openJournalService(getenv func(string) string) (ledgerService, func(), error) {
	path := getenv("PAYLEDGER_JOURNAL")
	if path == "" {
		path = "./payledger.journal"
	}
	if path == "off" {
		log.Println("payledger journal disabled (PAYLEDGER_JOURNAL=off); state is in-memory only")
		return journalService{l: ledger.New()}, func() {}, nil
	}

	j, err := store.Open(path)
	if err != nil {
		return nil, nil, err
	}
	l, res, err := ledger.Recover(j)
	if err != nil {
		_ = j.Close()
		return nil, nil, err
	}
	log.Printf("payledger journal %s: replayed %d records", path, res.Applied)
	if res.Truncated {
		// Recover already truncated the torn tail; say so loudly, because
		// it means the previous process died mid-write.
		log.Printf("payledger journal %s: discarded torn tail record (previous crash mid-write?)", path)
	}
	return journalService{l: l}, func() { _ = j.Close() }, nil
}
