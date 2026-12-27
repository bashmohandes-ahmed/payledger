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
//
// Refunds and reversals (Day 6):
//
//	POST /v1/transactions/{id}/reversals  refund all/part of a transaction
//	GET  /v1/transactions/{id}            transaction + refund position
//	GET  /v1/reversals/{id}               one reversal + refund position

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

	mux.HandleFunc("POST /v1/transactions/{id}/reversals", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			// AmountMinor omitted/0 refunds everything that remains;
			// a smaller amount is a partial refund (simple
			// two-account transfers only, see docs/refunds-and-reversals.md).
			AmountMinor int64  `json:"amount_minor,omitempty"`
			Reason      string `json:"reason,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, errors.New("invalid JSON body"), 422)
			return
		}
		view, dup, err := l.ReverseTransaction(r.Context(), ledger.ReverseTransactionRequest{
			IdempotencyKey:        req.IdempotencyKey,
			OriginalTransactionID: strings.TrimSpace(r.PathValue("id")),
			Amount:                req.AmountMinor,
			Reason:                req.Reason,
		})
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 201, reversalJSON(view, dup))
	})

	mux.HandleFunc("GET /v1/transactions/{id}", func(w http.ResponseWriter, r *http.Request) {
		view, err := l.GetTransaction(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 200, transactionJSON(view))
	})

	mux.HandleFunc("GET /v1/reversals/{id}", func(w http.ResponseWriter, r *http.Request) {
		view, err := l.GetReversal(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeError(w, err, statusFor(err))
			return
		}
		writeJSON(w, 200, reversalJSON(view, false))
	})

	return mux
}

// reversalJSON is the wire shape of a reversal: the link back to
// the original, the reversing entries, and the original's refund
// position after this refund. The idempotency key is not echoed:
// it is a client retry token, and the client already knows it.
func reversalJSON(view ledger.ReversalView, duplicate bool) map[string]any {
	r := view.Reversal
	out := map[string]any{
		"id":                         r.ID,
		"original_transaction_id":    r.OriginalTransactionID,
		"transaction_id":             r.TransactionID,
		"amount_minor":               r.Amount,
		"currency":                   r.Currency,
		"entries":                    r.Entries,
		"original_amount_minor":      view.OriginalAmount,
		"refunded_amount_minor":      view.RefundedAmount,
		"remaining_refundable_minor": view.RemainingRefundable,
		"created_at":                 r.CreatedAt.Format(time.RFC3339),
		"duplicate":                  duplicate,
	}
	if r.Reason != "" {
		out["reason"] = r.Reason
	}
	return out
}

// transactionJSON is the wire shape of a transaction plus its
// refund position. is_reversal marks a reversing transaction (with
// reversal_of_transaction_id naming what it refunds); reversals
// lists the refunds issued against an original, oldest first.
func transactionJSON(view ledger.TransactionView) map[string]any {
	tx := view.Transaction
	out := map[string]any{
		"id":                         tx.ID,
		"currency":                   tx.Currency,
		"entries":                    tx.Entries,
		"created_at":                 tx.CreatedAt.Format(time.RFC3339),
		"original_amount_minor":      view.OriginalAmount,
		"refunded_amount_minor":      view.RefundedAmount,
		"remaining_refundable_minor": view.RemainingRefundable,
		"is_reversal":                view.Reversal != nil,
	}
	if view.Reversal != nil {
		out["reversal_id"] = view.Reversal.ID
		out["reversal_of_transaction_id"] = view.Reversal.OriginalTransactionID
	}
	refunds := make([]map[string]any, 0, len(view.Reversals))
	for _, r := range view.Reversals {
		refund := map[string]any{
			"id":             r.ID,
			"transaction_id": r.TransactionID,
			"amount_minor":   r.Amount,
			"created_at":     r.CreatedAt.Format(time.RFC3339),
		}
		if r.Reason != "" {
			refund["reason"] = r.Reason
		}
		refunds = append(refunds, refund)
	}
	out["reversals"] = refunds
	return out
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
	case errors.Is(err, ledger.ErrUnknownAccount), errors.Is(err, ledger.ErrUnknownHold),
		errors.Is(err, ledger.ErrUnknownTransaction), errors.Is(err, ledger.ErrUnknownReversal):
		return 404
	case errors.Is(err, ledger.ErrAccountExists),
		errors.Is(err, ledger.ErrHoldNotActive),
		errors.Is(err, ledger.ErrCaptureKeyReused),
		errors.Is(err, ledger.ErrReversalKeyReused),
		errors.Is(err, ledger.ErrCannotReverseReversal):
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
