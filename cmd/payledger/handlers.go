package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/apimiddleware"
	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/openapi"
	"github.com/bashmohandes-ahmed/payledger/internal/pgstore"
)

// HTTP API. Amounts cross the wire as integer minor units
// (amount_minor / balance_minor), never floats — the same rule as
// the ledger core.
//
// Errors (Day 7) are structured and stable:
// {"error": {"code": "...", "message": "...", "request_id": "..."}}
// with a status that distinguishes malformed JSON (400), missing
// or invalid fields and insufficient funds (422), not-found (404)
// and state conflicts (409: duplicate account, settled hold).
// Clients branch on code, never on message text; messages are the
// sentinel error's own words, without wrapped detail (account IDs,
// balances) and internal failures collapse to a generic 500 — see
// apiErrorFor. Authentication, request IDs and rate limiting wrap
// this mux in internal/apimiddleware; GET /healthz stays open.
//
// Holds (Day 5):
//
//	POST /v1/holds                     reserve (phase one)
//	POST /v1/holds/{id}/capture        capture all/part (phase two)
//	POST /v1/holds/{id}/release        release without moving money
//	GET  /v1/holds/{id}                read one hold
//	GET  /v1/accounts/{id}/balance     posted / held / available
//
// OpenAPI contract (Day 12): GET /openapi.yaml serves the exact
// spec this build implements; GET /docs renders the reference
// from it. Both sit behind the same API-key auth as every
// non-health route — the contract is for key holders, and
// fail-closed stays the posture. See docs/openapi.md.
//
// Refunds and reversals (Day 6):
//
//	POST /v1/transactions/{id}/reversals  refund all/part of a transaction
//	GET  /v1/transactions/{id}            transaction + refund position
//	GET  /v1/reversals/{id}               one reversal + refund position

func newMux(l ledgerService) http.Handler {
	mux := http.NewServeMux()

	// Liveness only: the process is up. It deliberately does not
	// probe the store — a health check that fails on a slow disk
	// gets healthy processes killed; readiness is a separate
	// concern. Open (no key, no rate limit) via apimiddleware.
	mux.HandleFunc("GET "+apimiddleware.HealthPath, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(openapi.Spec())
	})

	mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		page, err := openapi.RenderReferenceHTML()
		if err != nil {
			// A spec the generator cannot read is a build bug;
			// fail as a generic 500, never serve partial docs.
			log.Printf("payledger request_id=%s docs render: %v",
				apimiddleware.RequestIDFromContext(r.Context()), err)
			apimiddleware.WriteError(w, r, http.StatusInternalServerError,
				apimiddleware.CodeInternal, "internal error")
			return
		}
		// The one HTML page this API serves. apimiddleware's
		// deny-all CSP is right for JSON; this page needs its
		// inline stylesheet and nothing else — no scripts, no
		// external assets, no framing.
		w.Header().Set("Content-Security-Policy",
			"default-src 'none'; style-src 'unsafe-inline'; "+
				"base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(page))
	})

	mux.HandleFunc("POST /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID       string `json:"id"`
			Currency string `json:"currency"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.ID == "" || req.Currency == "" {
			writeValidationError(w, r, "id and currency are required")
			return
		}
		if err := l.OpenAccount(r.Context(), req.ID, req.Currency); err != nil {
			writeDomainError(w, r, err)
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
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.IdempotencyKey == "" {
			writeValidationError(w, r, "idempotency_key is required")
			return
		}
		id, dup, err := l.Post(r.Context(), req.IdempotencyKey, req.Currency, req.Entries)
		if err != nil {
			writeDomainError(w, r, err)
			return
		}
		writeJSON(w, 201, map[string]any{"id": id, "duplicate": dup})
	})

	mux.HandleFunc("GET /v1/accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("id"))
		b, err := l.Balances(r.Context(), id)
		if err != nil {
			writeDomainError(w, r, err)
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
		if !decodeJSON(w, r, &req) {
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
				writeValidationError(w, r, "expires_at must be RFC 3339")
				return
			}
			holdReq.ExpiresAt = &expires
		}
		hold, dup, err := l.ReserveHold(r.Context(), holdReq)
		if err != nil {
			writeDomainError(w, r, err)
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
		if !decodeJSON(w, r, &req) {
			return
		}
		hold, txID, dup, err := l.CaptureHold(r.Context(),
			strings.TrimSpace(r.PathValue("id")), req.IdempotencyKey, req.AmountMinor)
		if err != nil {
			writeDomainError(w, r, err)
			return
		}
		writeJSON(w, 201, holdJSON(hold, dup, txID))
	})

	mux.HandleFunc("POST /v1/holds/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		hold, dup, err := l.ReleaseHold(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeDomainError(w, r, err)
			return
		}
		writeJSON(w, 200, holdJSON(hold, dup, ""))
	})

	mux.HandleFunc("GET /v1/holds/{id}", func(w http.ResponseWriter, r *http.Request) {
		hold, err := l.GetHold(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeDomainError(w, r, err)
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
		if !decodeJSON(w, r, &req) {
			return
		}
		view, dup, err := l.ReverseTransaction(r.Context(), ledger.ReverseTransactionRequest{
			IdempotencyKey:        req.IdempotencyKey,
			OriginalTransactionID: strings.TrimSpace(r.PathValue("id")),
			Amount:                req.AmountMinor,
			Reason:                req.Reason,
		})
		if err != nil {
			writeDomainError(w, r, err)
			return
		}
		writeJSON(w, 201, reversalJSON(view, dup))
	})

	mux.HandleFunc("GET /v1/transactions/{id}", func(w http.ResponseWriter, r *http.Request) {
		view, err := l.GetTransaction(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeDomainError(w, r, err)
			return
		}
		writeJSON(w, 200, transactionJSON(view))
	})

	mux.HandleFunc("GET /v1/reversals/{id}", func(w http.ResponseWriter, r *http.Request) {
		view, err := l.GetReversal(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil {
			writeDomainError(w, r, err)
			return
		}
		writeJSON(w, 200, reversalJSON(view, false))
	})

	// Path-only patterns catch the right path with the wrong
	// method, and the catch-all catches unknown paths, so routing
	// failures get the same structured error shape as everything
	// else instead of net/http's plain text.
	for path, allow := range map[string]string{
		apimiddleware.HealthPath:          "GET",
		"/openapi.yaml":                   "GET",
		"/docs":                           "GET",
		"/v1/accounts":                    "POST",
		"/v1/transactions":                "POST",
		"/v1/accounts/{id}/balance":       "GET",
		"/v1/holds":                       "POST",
		"/v1/holds/{id}/capture":          "POST",
		"/v1/holds/{id}/release":          "POST",
		"/v1/holds/{id}":                  "GET",
		"/v1/transactions/{id}/reversals": "POST",
		"/v1/transactions/{id}":           "GET",
		"/v1/reversals/{id}":              "GET",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", allow)
			apimiddleware.WriteError(w, r, http.StatusMethodNotAllowed,
				apimiddleware.CodeMethodNotAllowed, "method not allowed for this path")
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		apimiddleware.WriteError(w, r, http.StatusNotFound,
			apimiddleware.CodeNotFound, "no such route")
	})

	return mux
}

// maxRequestBody bounds JSON request bodies. Ledger requests are
// small; a megabyte is generous headroom for a many-entry
// transaction while refusing to buffer unbounded input.
const maxRequestBody = 1 << 20

// decodeJSON reads exactly one JSON value from the request body,
// writing a structured error and returning false on failure:
// 413 for an oversized body, 400 invalid_json for malformed JSON,
// trailing data or wrong field types. Decoder detail (byte
// offsets, Go type names) is not leaked to clients.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err := dec.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			apimiddleware.WriteError(w, r, http.StatusRequestEntityTooLarge,
				apimiddleware.CodeRequestTooLarge, "request body too large")
			return false
		}
		apimiddleware.WriteError(w, r, http.StatusBadRequest,
			apimiddleware.CodeInvalidJSON, "request body must be a single valid JSON object")
		return false
	}
	// A second value (or trailing garbage) means the client sent
	// something other than the one object this API reads.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		apimiddleware.WriteError(w, r, http.StatusBadRequest,
			apimiddleware.CodeInvalidJSON, "request body must be a single valid JSON object")
		return false
	}
	return true
}

func writeValidationError(w http.ResponseWriter, r *http.Request, message string) {
	apimiddleware.WriteError(w, r, http.StatusUnprocessableEntity,
		apimiddleware.CodeValidationFailed, message)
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

// apiErrorFor maps a domain error to its HTTP status, stable
// machine-readable code and client-safe message. The message is
// the sentinel's own text: wrapped detail (which account, what
// balance) stays server-side, so an error response never confirms
// more about other accounts than the code already says. Anything
// unrecognised is an internal failure: a generic 500, with the
// real error logged against the request ID for operators.
func apiErrorFor(err error) (status int, code, message string) {
	type mapping struct {
		target error
		status int
		code   string
	}
	for _, m := range []mapping{
		{ledger.ErrUnknownAccount, 404, "unknown_account"},
		{ledger.ErrUnknownHold, 404, "unknown_hold"},
		{ledger.ErrUnknownTransaction, 404, "unknown_transaction"},
		{ledger.ErrUnknownReversal, 404, "unknown_reversal"},
		{ledger.ErrAccountExists, 409, "account_exists"},
		{ledger.ErrHoldNotActive, 409, "hold_not_active"},
		{ledger.ErrCaptureKeyReused, 409, "capture_key_reused"},
		{ledger.ErrReversalKeyReused, 409, "reversal_key_reused"},
		{ledger.ErrCannotReverseReversal, 409, "cannot_reverse_reversal"},
		{ledger.ErrUnbalanced, 422, "unbalanced_entries"},
		{ledger.ErrCurrencyMismatch, 422, "currency_mismatch"},
		{ledger.ErrEmptyEntries, 422, "empty_entries"},
		{ledger.ErrZeroAmount, 422, "zero_amount_entry"},
		{ledger.ErrEmptyAccountID, 422, "empty_account_id"},
		{ledger.ErrInvalidCurrency, 422, "invalid_currency"},
		{ledger.ErrEmptyIdempotencyKey, 422, "empty_idempotency_key"},
		{ledger.ErrInsufficientAvailable, 422, "insufficient_available_balance"},
		{ledger.ErrInvalidHoldAmount, 422, "invalid_hold_amount"},
		{ledger.ErrCaptureExceedsHold, 422, "capture_exceeds_hold"},
		{ledger.ErrHoldSameAccount, 422, "hold_same_account"},
		{ledger.ErrHoldExpiryInPast, 422, "hold_expiry_in_past"},
		{ledger.ErrInvalidReversalAmount, 422, "invalid_reversal_amount"},
		{ledger.ErrRefundExceedsOriginal, 422, "refund_exceeds_original"},
		{ledger.ErrPartialReversalUnsupported, 422, "partial_reversal_unsupported"},
		{ledger.ErrInvalidReversalReason, 422, "invalid_reversal_reason"},
		{pgstore.ErrAmountOverflow, 422, "amount_overflow"},
		{pgstore.ErrTransactionExists, 409, "transaction_exists"},
	} {
		if errors.Is(err, m.target) {
			return m.status, m.code, m.target.Error()
		}
	}
	return 500, apimiddleware.CodeInternal, "internal error"
}

func writeDomainError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := apiErrorFor(err)
	if status == 500 {
		// The one place internal detail goes: the server log,
		// tied to the request ID the client can quote. API keys
		// never appear in domain errors, so this cannot leak one.
		log.Printf("payledger request_id=%s internal error: %v",
			apimiddleware.RequestIDFromContext(r.Context()), err)
	}
	apimiddleware.WriteError(w, r, status, code, message)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	apimiddleware.WriteJSON(w, status, v)
}
