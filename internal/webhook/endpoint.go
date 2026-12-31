package webhook

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

// Endpoint is one receiver a merchant/operator has registered for
// webhook deliveries.
//
// Secret holds the resolved signing secret in memory only. It is
// never persisted by this package, never written to the delivery
// log, and never included in errors (see String). SecretRef names
// where the secret lives in whatever secret manager the deployment
// uses ("vault:payledger/webhooks/checkout", say); the Postgres
// schema (migration 0006) stores only that reference, so a database
// leak does not hand out signing keys. Callers resolve the reference
// to bytes before registering the endpoint here.
type Endpoint struct {
	ID        string
	URL       string
	Secret    []byte
	SecretRef string
	// EventTypes is the subscription filter. Empty means "every
	// event type" — the common case for a receiver that wants the
	// full stream and routes internally. A non-empty filter matches
	// exactly the listed types; there is no wildcard syntax to get
	// subtly wrong.
	EventTypes []outbox.EventType
	Enabled    bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Validation failures. Callers match with errors.Is; the wrapped
// detail never contains the URL or the secret, because both can
// carry credentials an operator pasted by mistake and errors end up
// in logs.
var (
	ErrInvalidEndpointID   = errors.New("webhook: invalid endpoint id")
	ErrInvalidEndpointURL  = errors.New("webhook: invalid endpoint url")
	ErrInsecureEndpointURL = errors.New("webhook: endpoint url must use https (http is allowed only for loopback development endpoints)")
	ErrEndpointExists      = errors.New("webhook: endpoint already registered")
	ErrEndpointNotFound    = errors.New("webhook: endpoint not found")
)

// knownEventTypes is the filter vocabulary. Validating against it
// turns a typo ("transacton_posted") into a registration error
// instead of an endpoint that silently receives nothing — the worst
// webhook failure mode, because nobody notices until reconciliation.
var knownEventTypes = map[outbox.EventType]bool{
	outbox.EventAccountOpened:       true,
	outbox.EventTransactionPosted:   true,
	outbox.EventHoldReserved:        true,
	outbox.EventHoldCaptured:        true,
	outbox.EventHoldReleased:        true,
	outbox.EventHoldExpired:         true,
	outbox.EventTransactionReversed: true,
}

// Validate checks the endpoint is safe to deliver to. It does not
// mutate the endpoint; normalisation (deduplicating the filter,
// stamping timestamps) is the store's job at registration time.
func (e Endpoint) Validate() error {
	if e.ID != "" && !validEndpointID(e.ID) {
		return fmt.Errorf("%w: use 1-128 characters of [A-Za-z0-9._-]", ErrInvalidEndpointID)
	}
	if err := validateEndpointURL(e.URL); err != nil {
		return err
	}
	if len(e.Secret) == 0 {
		// Signing with an empty secret produces signatures anyone
		// can forge (Sign refuses too); refuse at registration so
		// the misconfiguration surfaces before the first event.
		return ErrEmptySecret
	}
	if e.SecretRef != "" && (len(e.SecretRef) > 512 || strings.ContainsAny(e.SecretRef, " \t\r\n")) {
		return errors.New("webhook: secret reference must be at most 512 characters without whitespace")
	}
	for _, t := range e.EventTypes {
		if !knownEventTypes[t] {
			return fmt.Errorf("webhook: unknown event type %q in endpoint filter", t)
		}
	}
	if !e.CreatedAt.IsZero() && !e.UpdatedAt.IsZero() && e.UpdatedAt.Before(e.CreatedAt) {
		return errors.New("webhook: endpoint updated_at is before created_at")
	}
	return nil
}

func validEndpointID(id string) bool {
	if len(id) > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

func validateEndpointURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: url is empty", ErrInvalidEndpointURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		// url.Parse errors echo the input; drop them deliberately.
		return fmt.Errorf("%w: url does not parse", ErrInvalidEndpointURL)
	}
	if !u.IsAbs() || u.Host == "" {
		return fmt.Errorf("%w: url must be absolute with a host", ErrInvalidEndpointURL)
	}
	if u.User != nil {
		// Credentials in the URL would be sent to the receiver and
		// copied into logs and error strings. Authentication is the
		// signature's job.
		return fmt.Errorf("%w: url must not contain userinfo credentials", ErrInvalidEndpointURL)
	}
	if u.Fragment != "" {
		// Fragments are never sent over HTTP; one here means the
		// operator pasted a browser URL, not a receiver URL.
		return fmt.Errorf("%w: url must not contain a fragment", ErrInvalidEndpointURL)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%w: url port is out of range", ErrInvalidEndpointURL)
		}
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		// Plain HTTP would expose signed payloads (amounts, account
		// IDs) and let anyone on the path replay them inside the
		// tolerance window. Loopback is the one exception: local
		// development receivers (examples/webhook-receiver) cannot
		// present a publicly trusted certificate, and loopback
		// traffic does not cross a network.
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return ErrInsecureEndpointURL
	default:
		return fmt.Errorf("%w: scheme must be https", ErrInvalidEndpointURL)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Wants reports whether the endpoint should receive an event of this
// type: enabled, and either subscribed to everything (empty filter)
// or explicitly to this type. Disabled endpoints keep their filter
// and history; disabling is a pause, not a deletion.
func (e Endpoint) Wants(t outbox.EventType) bool {
	if !e.Enabled {
		return false
	}
	if len(e.EventTypes) == 0 {
		return true
	}
	for _, want := range e.EventTypes {
		if want == t {
			return true
		}
	}
	return false
}

// String renders the endpoint for logs with the secret redacted.
// Without this, a stray %v/%+v on an Endpoint would print the signing
// secret into whatever log it landed in.
func (e Endpoint) String() string {
	return fmt.Sprintf("webhook.Endpoint{ID:%q URL:%q Secret:[redacted] SecretRef:%q EventTypes:%v Enabled:%v}",
		e.ID, e.URL, e.SecretRef, e.EventTypes, e.Enabled)
}

// GoString covers %#v, which would otherwise dump the secret bytes
// in Go syntax.
func (e Endpoint) GoString() string { return e.String() }

// clone returns a deep copy: the secret and filter slices must never
// be shared with callers, or a caller mutating its slice after
// registration would silently change what the dispatcher signs with.
func (e Endpoint) clone() Endpoint {
	e.Secret = append([]byte(nil), e.Secret...)
	e.EventTypes = append([]outbox.EventType(nil), e.EventTypes...)
	return e
}

// normalised is clone plus filter deduplication, preserving order.
func (e Endpoint) normalised() Endpoint {
	e = e.clone()
	seen := make(map[outbox.EventType]bool, len(e.EventTypes))
	filter := e.EventTypes[:0]
	for _, t := range e.EventTypes {
		if !seen[t] {
			seen[t] = true
			filter = append(filter, t)
		}
	}
	e.EventTypes = filter
	return e
}
