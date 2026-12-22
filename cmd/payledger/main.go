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
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

func main() {
	l, closeJournal, err := openLedger()
	if err != nil {
		log.Fatalf("payledger: %v", err)
	}
	defer closeJournal()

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
		if err := l.OpenAccount(req.ID, req.Currency); err != nil {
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
		id, dup, err := l.Post(req.IdempotencyKey, req.Currency, req.Entries)
		if err != nil {
			http.Error(w, `{"error":"`+err.Error()+`"}`, 422)
			return
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "duplicate": dup})
	})

	mux.HandleFunc("GET /v1/accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("id"))
		b, err := l.Balance(id)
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

// openLedger builds the ledger according to PAYLEDGER_JOURNAL:
//   - unset: ./payledger.journal (durable, the default — a ledger that
//     forgets on restart is a demo, not a ledger)
//   - "off": purely in-memory, state lost on exit
//   - anything else: that path is the journal file
//
// An existing journal is replayed before serving, and the replay summary is
// logged so an operator can see recovery actually happened.
func openLedger() (*ledger.Ledger, func(), error) {
	path := os.Getenv("PAYLEDGER_JOURNAL")
	if path == "" {
		path = "./payledger.journal"
	}
	if path == "off" {
		log.Println("payledger journal disabled (PAYLEDGER_JOURNAL=off); state is in-memory only")
		return ledger.New(), func() {}, nil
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
	return l, func() { _ = j.Close() }, nil
}
