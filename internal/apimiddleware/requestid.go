package apimiddleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

// HeaderRequestID is the correlation header echoed on every
// response, success or error, including health checks and routing
// 404/405s (this middleware is the outermost layer).
const HeaderRequestID = "X-Request-ID"

type contextKey int

const (
	requestIDContextKey contextKey = iota
	identityContextKey
	keyLabelContextKey
)

// RequestIDFromContext returns the request ID assigned by the
// RequestID middleware, or "" if the request never passed through
// it (only possible in unit tests calling handlers directly).
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDContextKey).(string)
	return id
}

// ValidRequestID reports whether an inbound X-Request-ID is safe to
// honour. A client-supplied ID is useful for end-to-end tracing,
// but it ends up in logs and error bodies, so it is accepted only
// in a conservative shape: 8–128 characters of letters, digits,
// '.', '_' and '-'. Anything else (spaces, slashes, control or
// non-ASCII bytes, absurd lengths) is replaced, never reflected.
func ValidRequestID(id string) bool {
	if len(id) < 8 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	return true
}

var fallbackCounter atomic.Uint64

// NewRequestID mints a fresh ID: "req_" plus 128 bits of crypto
// randomness, hex-encoded. If the system RNG somehow fails, it
// falls back to time plus a process-wide counter — still unique
// enough for correlation, which is all an ID promises (it is not
// a secret and grants nothing).
func NewRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "req_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("req_%x_%d", time.Now().UnixNano(), fallbackCounter.Add(1))
}

// RequestID honours a valid inbound X-Request-ID, replaces a
// malformed or missing one, stores the result in the request
// context, and echoes it on the response before the next handler
// runs — so even a handler that fails still answers with the ID.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(HeaderRequestID)
		if !ValidRequestID(id) {
			id = NewRequestID()
		}
		w.Header().Set(HeaderRequestID, id)
		ctx := context.WithValue(r.Context(), requestIDContextKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
