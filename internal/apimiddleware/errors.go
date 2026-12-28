package apimiddleware

import (
	"encoding/json"
	"net/http"
)

// Stable machine-readable error codes returned by the middleware
// itself. Handler-level domain codes (unknown_account,
// insufficient_available_balance, ...) live with the handlers that
// map ledger errors; both follow the same rule: a code, once
// published, never changes meaning, so clients can branch on it.
const (
	CodeUnauthorized     = "unauthorized"
	CodeRateLimited      = "rate_limited"
	CodeNotFound         = "not_found"
	CodeMethodNotAllowed = "method_not_allowed"
	CodeInvalidJSON      = "invalid_json"
	CodeValidationFailed = "validation_failed"
	CodeRequestTooLarge  = "request_too_large"
	CodeInternal         = "internal_error"
)

// ErrorDetail is the single error shape every non-2xx API response
// uses (Day 7). Before this, errors were {"error": "<text>"} and
// clients had to string-match prose; now Code is the contract,
// Message is for humans, and RequestID ties the response to the
// X-Request-ID header (and to server logs) so a client reporting a
// failure can name the exact request.
type ErrorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

// ErrorBody wraps ErrorDetail under the "error" key:
// {"error": {"code": ..., "message": ..., "request_id": ...}}.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// WriteError sends a structured error. The message must be safe to
// show a client: callers pass a fixed, human-readable sentence,
// never a wrapped internal error (database text, file paths, key
// material). Internal detail belongs in server logs, keyed by the
// request ID the client can quote back.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	WriteJSON(w, status, ErrorBody{Error: ErrorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestIDFromContext(r.Context()),
	}})
}

// WriteJSON sends v as a JSON response with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
