package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

func main() {
	l := ledger.New()
	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID, Currency string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.Currency == "" {
			http.Error(w, `{"error":"id and currency required"}`, 422)
			return
		}
		if err := l.OpenAccount(req.ID, req.Currency); err != nil {
			http.Error(w, `{"error":"`+err.Error()+`"}`, 409)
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

	log.Println("payledger listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", mux))
}
