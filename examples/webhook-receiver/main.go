// Command webhook-receiver is a minimal example of verifying a
// PayLedger webhook delivery before acknowledging it.
//
//	PAYLEDGER_WEBHOOK_SECRET=whsec_... go run ./examples/webhook-receiver
//
// It is an example, not a production endpoint: a real receiver must
// also persist the event and dedupe on its ID, because delivery is
// at-least-once.
package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/webhook"
)

func main() {
	secret := os.Getenv("PAYLEDGER_WEBHOOK_SECRET")
	if secret == "" {
		log.Fatal("set PAYLEDGER_WEBHOOK_SECRET")
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8090"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks/payledger", func(w http.ResponseWriter, r *http.Request) {
		// Verify against the raw body as sent; never re-encode JSON.
		payload, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		header := r.Header.Get(webhook.HeaderName)
		if err := webhook.Verify([]byte(secret), header, payload, time.Now(), 0); err != nil {
			// Log the failure class, not the payload or signature.
			log.Printf("rejected delivery: %v", err)
			http.Error(w, "signature verification failed", http.StatusBadRequest)
			return
		}
		fmt.Printf("verified delivery: %s\n", payload)
		w.WriteHeader(http.StatusNoContent)
	})

	log.Printf("listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
