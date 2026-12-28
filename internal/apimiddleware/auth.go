package apimiddleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
)

// HealthPath is the liveness endpoint. It stays open — no API key,
// no rate limit — because load balancers and Kubernetes probes do
// not carry client credentials, and it reveals nothing beyond
// "the process is up" (no store, config or version detail).
const HealthPath = "/healthz"

// Key length bounds. Keys are meant to be machine-generated
// (openssl rand -hex 32); the floor keeps a human-chosen password
// from quietly becoming a bearer credential for money movement.
const (
	minAPIKeyLen = 16
	maxAPIKeyLen = 512
	maxLabelLen  = 64
)

type keyEntry struct {
	label  string
	digest [sha256.Size]byte
}

// KeyStore holds the configured API keys as SHA-256 digests only.
// The plaintext keys exist in the environment and in the client's
// hands; this process never stores, logs or echoes them. A fast
// hash is the right tool here (unlike passwords): keys are
// high-entropy random strings, so there is no dictionary to slow
// down, and digest comparison can be constant-time. See ADR 0006.
type KeyStore struct {
	entries []keyEntry
}

// ParseAPIKeys parses PAYLEDGER_API_KEYS: a comma-separated list of
// "label:key" pairs, e.g. "checkout:9f2c...,billing:41ab...".
// The label names the key for rate limiting and logs, so rotation
// is: add the new label, deploy clients onto it, remove the old.
// A bare key without a label gets an automatic "key-N" label.
// Keys must not contain commas; a key may contain colons when it
// follows a label (only the first colon splits).
//
// Error messages never include the offending entry: a mistyped
// config must not spray key material into startup logs.
func ParseAPIKeys(raw string) (*KeyStore, error) {
	store := &KeyStore{}
	labels := map[string]bool{}
	digests := map[[sha256.Size]byte]bool{}
	for i, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("PAYLEDGER_API_KEYS entry %d is empty", i+1)
		}
		label, key := "", part
		if before, after, ok := strings.Cut(part, ":"); ok {
			label, key = strings.TrimSpace(before), strings.TrimSpace(after)
		}
		if label == "" {
			label = fmt.Sprintf("key-%d", i+1)
		}
		if !validLabel(label) {
			return nil, fmt.Errorf("PAYLEDGER_API_KEYS entry %d has an invalid label (letters, digits, '-' and '_', max %d chars)", i+1, maxLabelLen)
		}
		if len(key) < minAPIKeyLen || len(key) > maxAPIKeyLen {
			return nil, fmt.Errorf("PAYLEDGER_API_KEYS entry %d (label %q): key must be %d-%d characters; generate one with: openssl rand -hex 32", i+1, label, minAPIKeyLen, maxAPIKeyLen)
		}
		if labels[label] {
			return nil, fmt.Errorf("PAYLEDGER_API_KEYS label %q is used twice", label)
		}
		digest := sha256.Sum256([]byte(key))
		if digests[digest] {
			return nil, fmt.Errorf("PAYLEDGER_API_KEYS entry %d (label %q) repeats an earlier key; each label needs its own key", i+1, label)
		}
		labels[label] = true
		digests[digest] = true
		store.entries = append(store.entries, keyEntry{label: label, digest: digest})
	}
	if len(store.entries) == 0 {
		return nil, fmt.Errorf("PAYLEDGER_API_KEYS contains no keys")
	}
	return store, nil
}

func validLabel(label string) bool {
	if len(label) == 0 || len(label) > maxLabelLen {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_':
		default:
			return false
		}
	}
	return true
}

// Len reports how many keys are configured.
func (s *KeyStore) Len() int { return len(s.entries) }

// Labels returns the configured key labels (safe to log; the keys
// themselves are not retained anywhere in this process).
func (s *KeyStore) Labels() []string {
	labels := make([]string, len(s.entries))
	for i, e := range s.entries {
		labels[i] = e.label
	}
	return labels
}

// Authenticate checks a presented key against every configured
// digest in constant time and returns the matching label. It does
// not stop at the first match, so response timing does not reveal
// which entry (or how many entries) a guess was compared against.
func (s *KeyStore) Authenticate(presented string) (label string, ok bool) {
	digest := sha256.Sum256([]byte(presented))
	matched := -1
	for i, e := range s.entries {
		if subtle.ConstantTimeCompare(digest[:], e.digest[:]) == 1 {
			matched = i
		}
	}
	if matched < 0 {
		return "", false
	}
	return s.entries[matched].label, true
}

// IdentityFromContext returns the rate-limit identity assigned by
// the auth middleware ("key:<label>"), or "" when the request was
// not authenticated (health check, or unauthenticated dev mode) —
// the rate limiter then falls back to the client IP.
func IdentityFromContext(ctx context.Context) string {
	id, _ := ctx.Value(identityContextKey).(string)
	return id
}

// KeyLabelFromContext returns the label of the API key that
// authenticated this request, or "" if none did. Labels are safe
// to log; keys never enter the context.
func KeyLabelFromContext(ctx context.Context) string {
	label, _ := ctx.Value(keyLabelContextKey).(string)
	return label
}

// presentedKey extracts the API key from Authorization: Bearer
// <key> or X-API-Key: <key>. Both headers carrying different keys
// is ambiguous — one of them is not what the client thinks it
// sent — so it is rejected rather than guessed at.
func presentedKey(r *http.Request) (key string, present, ambiguous bool) {
	var bearer string
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, rest, ok := strings.Cut(auth, " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			bearer = strings.TrimSpace(rest)
		}
	}
	headerKey := strings.TrimSpace(r.Header.Get("X-API-Key"))
	switch {
	case bearer != "" && headerKey != "" && bearer != headerKey:
		return "", true, true
	case bearer != "":
		return bearer, true, false
	case headerKey != "":
		return headerKey, true, false
	default:
		return "", false, false
	}
}

// RequireAPIKey rejects unauthenticated requests with a structured
// 401, except the health endpoint. A nil or empty store is a
// programming error, not a mode: unauthenticated local development
// is an explicit config choice (see LoadConfig) that skips this
// middleware entirely, so it can never happen by accident here.
func RequireAPIKey(store *KeyStore, next http.Handler) http.Handler {
	if store == nil || store.Len() == 0 {
		panic("apimiddleware: RequireAPIKey needs a non-empty KeyStore")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HealthPath {
			next.ServeHTTP(w, r)
			return
		}
		key, present, ambiguous := presentedKey(r)
		label, ok := "", false
		if present && !ambiguous {
			label, ok = store.Authenticate(key)
		}
		if !ok {
			// One message for missing, wrong and ambiguous keys:
			// distinguishing them helps an attacker, not a client.
			w.Header().Set("WWW-Authenticate", `Bearer realm="payledger"`)
			WriteError(w, r, http.StatusUnauthorized, CodeUnauthorized,
				"a valid API key is required (Authorization: Bearer <key> or X-API-Key: <key>)")
			return
		}
		ctx := context.WithValue(r.Context(), keyLabelContextKey, label)
		ctx = context.WithValue(ctx, identityContextKey, "key:"+label)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
