package outbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Publisher delivers one event to wherever consumers live. Returning
// nil means "accepted": the relay marks the event published and never
// sends it again. Returning an error schedules a retry with backoff,
// and eventually the dead-letter queue.
//
// Delivery is at-least-once: a crash after a successful Publish but
// before the relay records it redelivers the same event ID. Every
// consumer must deduplicate on Envelope.ID — that is the contract,
// stated here because no publisher can make it exactly-once.
type Publisher interface {
	Publish(ctx context.Context, ev Event) error
}

// LogPublisher writes each envelope as one JSON line. It is the
// honest default for local runs and demos: events are visible, and
// nothing claims a broker exists where none does.
type LogPublisher struct {
	W  io.Writer
	mu sync.Mutex // one line at a time, even if relays share a writer
}

func (p *LogPublisher) Publish(_ context.Context, ev Event) error {
	line, err := MarshalEnvelope(ev)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.W.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("write event %s to log: %w", ev.ID, err)
	}
	return nil
}

// HTTPPublisher POSTs the envelope JSON to a consumer endpoint. Any
// 2xx is acceptance; anything else (including a timeout) is a failed
// attempt the relay retries. Headers let operators pass an API key
// or tenant routing without this package inventing an auth scheme —
// signed webhooks proper are Day 8's job, built on this relay.
type HTTPPublisher struct {
	URL     string
	Client  *http.Client // nil = 10s-timeout default
	Headers map[string]string
}

// Validate checks the endpoint is a usable http(s) URL, so a typo
// fails relay startup instead of dead-lettering every event.
func (p *HTTPPublisher) Validate() error {
	u, err := url.Parse(p.URL)
	if err != nil {
		return fmt.Errorf("publisher url %q: %w", p.URL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("publisher url %q must be an absolute http(s) URL", p.URL)
	}
	return nil
}

func (p *HTTPPublisher) Publish(ctx context.Context, ev Event) error {
	body, err := MarshalEnvelope(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build publish request for %s: %w", ev.ID, err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Routing/dedupe headers mirror the envelope so consumers can
	// filter before reading the body. The event ID doubles as the
	// idempotency key a well-behaved consumer stores.
	req.Header.Set("X-PayLedger-Event-Id", ev.ID)
	req.Header.Set("X-PayLedger-Event-Type", string(ev.Type))
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("publish event %s: %w", ev.ID, err)
	}
	defer resp.Body.Close()
	// Drain a bounded slice for the error message, then close so the
	// connection can be reused.
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(snippet))
		if msg != "" {
			return fmt.Errorf("publish event %s: consumer returned %s: %s", ev.ID, resp.Status, msg)
		}
		return fmt.Errorf("publish event %s: consumer returned %s", ev.ID, resp.Status)
	}
	return nil
}
