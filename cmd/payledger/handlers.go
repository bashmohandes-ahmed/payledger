package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// HTTP API. Amounts cross the wire as integer minor units
// (amount_minor / balance_minor), never floats — the same rule as
// the ledger core. Errors are {"error": "..."} with a status that
// distinguishes not-found (404), state conflicts (409: duplicate
// account, settled hold) and validation/insufficient funds (422).
//
// Holds (Day 5):
//
//	POST /v1/holds                     reserve (phase one)
//	POST /v1/holds/{id}/capture        capture all/part (phase two)
//	POST /v1/holds/{id}/release        release without moving money
//	GET  /v1/holds/{id}                read one hold
//	GET  /v1/accounts/{id}/balance     posted / held / available

func newMux(l ledgerService) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID       string `json:"id"`
			Currency string `json:"currency"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.Currency == "" {
			writeError(w, errors.New("id and currency required"), 422)
			return
		}
		if err := l.OpenAccount(r.Context(), req.ID, req.Currency); err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 201, map[string]string{"id": req.ID, "currency": req.Currency})
	})

	mux.HandleFunc("POST /v1/transactions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string         `json:"idempotency_key"`
			Currency       string         `json:"currency"`
			Entries        []ledger.Entry `json:"entries"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.IdempotencyKey == "" {
			writeError(w, errors.New("idempotency_key required"), 422)
			return
		}
		id, dup, err := l.Post(r.Context(), req.IdempotencyKey, req.Currency, req.Entries)
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 201, map[string]any{"id": id, "duplicate": dup})
	})

	mux.HandleFunc("GET /v1/accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("id"))
		b, err := l.Balances(r.Context(), id)
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		// balance_minor is the original Day 1 field (posted balance),
		// kept so existing clients do not break; held/available are
		// the Day 5 additions.
		writeJSON(w, 200, map[string]any{
			"account":         id,
			"currency":        b.Currency,
			"balance_minor":   b.Posted,
			"posted_minor":    b.Posted,
			"held_minor":      b.Held,
			"available_minor": b.Available,
		})
	})

	mux.HandleFunc("POST /v1/holds", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			Account        string `json:"account"`
			Destination    string `json:"destination"`
			AmountMinor    int64  `json:"amount_minor"`
			ExpiresAt      string `json:"expires_at,omitempty"` // RFC 3339
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, errors.New("invalid JSON body"), 422)
			return
		}
		holdReq := ledger.ReserveHoldRequest{
			IdempotencyKey: req.IdempotencyKey,
			AccountID:      req.Account,
			DestinationID:  req.Destination,
			Amount:         req.AmountMinor,
		}
		if req.ExpiresAt != "" {
			expires, err := time.Parse(time.RFC3339, req.ExpiresAt)
			if err != nil {
				writeError(w, errors.New("expires_at must be RFC 3339"), 422)
				return
			}
			holdReq.ExpiresAt = &expires
		}
		hold, dup, err := l.ReserveHold(r.Context(), holdReq)
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 201, holdJSON(hold, dup, ""))
	})

	mux.HandleFunc("POST /v1/holds/{id}/capture", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			// AmountMinor omitted/0 captures the full hold; a smaller
			// amount is a partial capture and releases the remainder.
			AmountMinor int64 `json:"amount_minor,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, errors.New("invalid JSON body"), 422)
			return
		}
		hold, txID, dup, err := l.CaptureHold(r.Context(),
			strings.TrimSpace(r.PathValue("id")), req.IdempotencyKey, req.AmountMinor)
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 201, holdJSON(hold, dup, txID))
	})

	mux.HandleFunc("POST /v1/holds/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		hold, dup, err := l.ReleaseHold(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 200, holdJSON(hold, dup, ""))
	})

	mux.HandleFunc("GET /v1/holds/{id}", func(w http.ResponseWriter, r *http.Request) {
		hold, err := l.GetHold(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 200, holdJSON(hold, false, ""))
	})

	return mux
}

// holdJSON is the wire shape of a hold. Reserve/capture idempotency
// keys are not echoed: they are client retry tokens, and the client
// already knows them.
func holdJSON(h ledger.Hold, duplicate bool, captureTxID string) map[string]any {
	if captureTxID == "" {
		captureTxID = h.CaptureTxID
	}
	out := map[string]any{
		"id":                    h.ID,
		"account":               h.AccountID,
		"destination":           h.DestinationID,
		"amount_minor":          h.Amount,
		"captured_amount_minor": h.CapturedAmount,
		"currency":              h.Currency,
		"state":                 string(h.State),
		"created_at":            h.CreatedAt.Format(time.RFC3339),
		"duplicate":             duplicate,
	}
	if h.ExpiresAt != nil {
		out["expires_at"] = h.ExpiresAt.Format(time.RFC3339)
	}
	if h.SettledAt != nil {
		out["settled_at"] = h.SettledAt.Format(time.RFC3339)
	}
	if captureTxID != "" {
		out["capture_transaction_id"] = captureTxID
	}
	return out
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, ledger.ErrUnknownAccount), errors.Is(err, ledger.ErrUnknownHold):
		return 404
	case errors.Is(err, ledger.ErrAccountExists),
		errors.Is(err, ledger.ErrHoldNotActive),
		errors.Is(err, ledger.ErrCaptureKeyReused):
		return 409
	default:
		return 422
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error, status int) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
