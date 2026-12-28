// Package webhook is the signing core for outbound webhooks
// (roadmap Day 8): HMAC-SHA256 signatures over "<timestamp>.<payload>"
// with a replay window, in the header shape receivers already know
// from Stripe-style integrations:
//
//	PayLedger-Signature: t=1767225600,v1=<hex hmac-sha256>
//
// Delivery (retry with backoff, delivery log) is the rest of Day 8
// and deliberately not here yet; this package is the part receivers
// depend on, so it lands first and stands alone.
//
// The timestamp is inside the signed bytes, not just alongside them:
// a captured (payload, signature) pair cannot be re-dated to escape
// the replay window, because changing t changes the HMAC.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// HeaderName is the HTTP header carrying the signature.
const HeaderName = "PayLedger-Signature"

// DefaultTolerance is the replay window Verify applies when the
// caller passes a non-positive tolerance: five minutes, matching
// common receiver practice — generous for clock skew, short enough
// that a leaked delivery is not replayable all day.
const DefaultTolerance = 5 * time.Minute

var (
	// ErrEmptySecret: signing or verifying with no secret would
	// produce signatures anyone can forge, so it is an error,
	// never a silent no-op.
	ErrEmptySecret = errors.New("webhook: empty signing secret")
	// ErrMalformedHeader: the header is not t=<unix>,v1=<hex>[,...].
	ErrMalformedHeader = errors.New("webhook: malformed signature header")
	// ErrStaleTimestamp: the signed timestamp is outside the
	// tolerance window (too old, or too far in the future).
	ErrStaleTimestamp = errors.New("webhook: timestamp outside tolerance")
	// ErrSignatureMismatch: no v1 signature matches the payload.
	ErrSignatureMismatch = errors.New("webhook: signature mismatch")
)

// Sign returns the header value for payload at time t under secret.
// The payload is signed exactly as sent; callers must not re-encode
// JSON between signing and sending, or receivers will (correctly)
// reject it.
func Sign(secret []byte, t time.Time, payload []byte) (string, error) {
	if len(secret) == 0 {
		return "", ErrEmptySecret
	}
	ts := t.Unix()
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac(secret, ts, payload))), nil
}

// Verify checks header against payload under secret. It accepts if
// any v1 signature in the header matches, so a sender can sign with
// both the old and new secret during rotation and receivers holding
// either one still verify. now is injected so tests (and receivers
// with their own clock policy) are exact.
func Verify(secret []byte, header string, payload []byte, now time.Time, tolerance time.Duration) error {
	if len(secret) == 0 {
		return ErrEmptySecret
	}
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	ts, signatures, err := parseHeader(header)
	if err != nil {
		return err
	}
	age := now.Sub(time.Unix(ts, 0))
	if age > tolerance || age < -tolerance {
		return fmt.Errorf("%w: t=%d now=%d tolerance=%s", ErrStaleTimestamp, ts, now.Unix(), tolerance)
	}
	expected := mac(secret, ts, payload)
	for _, sig := range signatures {
		// hmac.Equal is constant-time; a plain bytes.Equal would
		// leak how many leading bytes matched.
		if hmac.Equal(sig, expected) {
			return nil
		}
	}
	return ErrSignatureMismatch
}

func mac(secret []byte, ts int64, payload []byte) []byte {
	h := hmac.New(sha256.New, secret)
	// "<unix>." prefix binds the timestamp into the signature.
	h.Write([]byte(strconv.FormatInt(ts, 10)))
	h.Write([]byte{'.'})
	h.Write(payload)
	return h.Sum(nil)
}

func parseHeader(header string) (int64, [][]byte, error) {
	var ts int64
	var haveTS bool
	var signatures [][]byte
	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || value == "" {
			return 0, nil, fmt.Errorf("%w: %q", ErrMalformedHeader, part)
		}
		switch key {
		case "t":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return 0, nil, fmt.Errorf("%w: bad timestamp %q", ErrMalformedHeader, value)
			}
			ts, haveTS = parsed, true
		case "v1":
			sig, err := hex.DecodeString(value)
			if err != nil || len(sig) != sha256.Size {
				return 0, nil, fmt.Errorf("%w: bad v1 signature", ErrMalformedHeader)
			}
			signatures = append(signatures, sig)
		default:
			// Unknown keys are ignored, not rejected: a future v2
			// scheme must not break today's receivers.
		}
	}
	if !haveTS || len(signatures) == 0 {
		return 0, nil, fmt.Errorf("%w: need t and at least one v1", ErrMalformedHeader)
	}
	return ts, signatures, nil
}
