package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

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

func main() {
	l, closeStore, err := openService(os.Getenv)
	if err != nil {
		log.Fatalf("payledger: %v", err)
	}
	defer closeStore()

	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID       string `json:"id"`
			Currency string `json:"currency"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.Currency == "" {
			http.Error(w, `{"error":"id and currency required"}`, 422)
			return
		}
		if err := l.OpenAccount(r.Context(), req.ID, req.Currency); err != nil {
			status := 422
			if errors.Is(err, ledger.ErrAccountExists) {
				status = 409
			}
			http.Error(w, `{"error":"`+err.Error()+`"}`, status)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": req.ID, "currency": req.Currency})
	})

	mux.HandleFunc("POST /v1/transactions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string         `json:"idempotency_key"`
			Currency       string         `json:"currency"`
			Entries        []ledger.Entry `json:"entries"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.IdempotencyKey == "" {
			http.Error(w, `{"error":"idempotency_key required"}`, 422)
			return
		}
		id, dup, err := l.Post(r.Context(), req.IdempotencyKey, req.Currency, req.Entries)
		if err != nil {
			http.Error(w, `{"error":"`+err.Error()+`"}`, 422)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "duplicate": dup})
	})

	mux.HandleFunc("GET /v1/accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("id"))
		b, err := l.Balance(r.Context(), id)
		if err != nil {
			http.Error(w, `{"error":"unknown account"}`, 404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"account": id, "balance_minor": b})
	})

	srv := &http.Server{Addr: ":8080", Handler: mux}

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
