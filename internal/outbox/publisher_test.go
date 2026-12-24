package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLogPublisherWritesEnvelopeLine(t *testing.T) {
	var buf bytes.Buffer
	p := &LogPublisher{W: &buf}
	ev, _ := NewAccountOpened("alice", "EUR", time.Now())
	if err := p.Publish(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(buf.Bytes(), &env); err != nil {
		t.Fatalf("log line is not an envelope: %v (%q)", err, buf.String())
	}
	if env.ID != ev.ID || !strings.HasSuffix(buf.String(), "\n") {
		t.Fatalf("envelope = %+v", env)
	}
}

func TestHTTPPublisherDeliversWithHeaders(t *testing.T) {
	ev, _ := NewTransactionPosted("tx_1", "EUR", nil, time.Now())
	var gotID, gotType, gotKey string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = r.Header.Get("X-PayLedger-Event-Id")
		gotType = r.Header.Get("X-PayLedger-Event-Type")
		gotKey = r.Header.Get("X-Api-Key")
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	p := &HTTPPublisher{URL: srv.URL, Headers: map[string]string{"X-Api-Key": "secret"}}
	if err := p.Publish(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if gotID != ev.ID || gotType != "transaction_posted" || gotKey != "secret" {
		t.Fatalf("headers id=%q type=%q key=%q", gotID, gotType, gotKey)
	}
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil || env.ID != ev.ID {
		t.Fatalf("body envelope = %+v err=%v", env, err)
	}
}

func TestHTTPPublisherNon2xxIsFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "consumer exploded", http.StatusInternalServerError)
	}))
	defer srv.Close()
	ev, _ := NewAccountOpened("alice", "EUR", time.Now())
	err := (&HTTPPublisher{URL: srv.URL}).Publish(context.Background(), ev)
	if err == nil || !strings.Contains(err.Error(), "500") ||
		!strings.Contains(err.Error(), "consumer exploded") {
		t.Fatalf("err = %v, want status + body snippet", err)
	}
}

func TestHTTPPublisherValidate(t *testing.T) {
	for _, bad := range []string{"", "not a url", "ftp://example.com/x", "/relative"} {
		if err := (&HTTPPublisher{URL: bad}).Validate(); err == nil {
			t.Errorf("URL %q should not validate", bad)
		}
	}
	if err := (&HTTPPublisher{URL: "https://consumer.example/events"}).Validate(); err != nil {
		t.Errorf("valid URL rejected: %v", err)
	}
}
