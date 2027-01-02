// Package payledger is the Go client SDK for the PayLedger API
// (Day 13). It covers every operation in api/openapi.yaml with
// typed requests/responses, structured errors carrying the server's
// stable error code, and retry helpers that are safe by
// construction:
//
//   - A request is retried only when replaying it cannot apply an
//     effect twice: GETs always, mutations only when they carry an
//     idempotency key (the server applies a key at most once and
//     reports duplicate=true on replay), plus hold release, which
//     the server defines as idempotent. OpenAccount is never
//     retried: a replay after a lost response would surface as
//     account_exists and hide whether the first call succeeded.
//   - Retries happen on network errors, 429 and 502/503/504, with
//     exponential backoff and jitter; a Retry-After header wins
//     over the computed backoff (capped). 4xx domain errors are
//     returned immediately — retrying an unbalanced transaction
//     will not balance it.
//   - The same idempotency key is reused across retries of one
//     call. Helpers that generate a key generate it once, before
//     the first attempt.
//
// Amounts are integer minor units everywhere, never floats — the
// same rule as the ledger core.
package payledger

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one PayLedger deployment.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	retry      RetryPolicy
	// sleep and jitter are fields so tests can make retries
	// instant and deterministic; production uses the defaults.
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(max time.Duration) time.Duration
}

// RetryPolicy bounds automatic retries. The zero value is valid
// and means the defaults (3 attempts, 200ms base, 5s cap).
type RetryPolicy struct {
	MaxAttempts int           // total attempts including the first
	BaseDelay   time.Duration // first backoff; doubles each retry
	MaxDelay    time.Duration // cap for backoff and Retry-After
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = 3
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = 200 * time.Millisecond
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = 5 * time.Second
	}
	return p
}

// Option configures a Client.
type Option func(*Client)

// WithAPIKey sets the bearer key sent on every request except
// Health (the server keeps /healthz open; sending no key there
// also proves liveness does not depend on auth).
func WithAPIKey(key string) Option {
	return func(c *Client) { c.apiKey = key }
}

// WithHTTPClient substitutes the HTTP client (timeouts, transport,
// test servers). The SDK sets no timeout of its own: callers bound
// calls with context, the Go idiom.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.httpClient = h }
}

// WithRetryPolicy overrides the retry bounds. MaxAttempts=1
// disables retries.
func WithRetryPolicy(p RetryPolicy) Option {
	return func(c *Client) { c.retry = p.withDefaults() }
}

// New builds a client for baseURL (e.g. "https://ledger.example.com"
// or an httptest server URL). A trailing slash is ignored.
func New(baseURL string, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: http.DefaultClient,
		retry:      RetryPolicy{}.withDefaults(),
		sleep: func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
		jitter: func(max time.Duration) time.Duration {
			if max <= 0 {
				return 0
			}
			return time.Duration(mathrand.Int64N(int64(max)))
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// APIError is the server's structured error:
// {"error": {"code", "message", "request_id"}}. Branch on Code,
// never on Message. Use errors.As to extract it.
type APIError struct {
	Status    int
	Code      string
	Message   string
	RequestID string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("payledger: %s (HTTP %d, request %s): %s",
		e.Code, e.Status, e.RequestID, e.Message)
}

// IsCode reports whether err is an APIError with the given stable
// code (e.g. "unknown_account", "insufficient_available_balance").
func IsCode(err error, code string) bool {
	var apiErr *APIError
	return AsAPIError(err, &apiErr) && apiErr.Code == code
}

// AsAPIError is errors.As specialised for *APIError.
func AsAPIError(err error, target **APIError) bool {
	for err != nil {
		if e, ok := err.(*APIError); ok {
			*target = e
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// NewIdempotencyKey returns a random 128-bit hex key. Generate one
// per logical operation and reuse it across manual retries too —
// that reuse is what makes a retry safe.
func NewIdempotencyKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is a broken platform; a timestamp
		// key would risk collisions, so fail loudly instead.
		panic(fmt.Sprintf("payledger: crypto/rand: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// --- wire types (mirror api/openapi.yaml) ---

type Account struct {
	ID       string `json:"id"`
	Currency string `json:"currency"`
}

type Entry struct {
	Account string `json:"account"`
	Amount  int64  `json:"amount"` // minor units; negative = debit out
}

type PostTransactionRequest struct {
	IdempotencyKey string  `json:"idempotency_key"`
	Currency       string  `json:"currency"`
	Entries        []Entry `json:"entries"`
}

type PostTransactionResponse struct {
	ID        string `json:"id"`
	Duplicate bool   `json:"duplicate"`
}

type Balance struct {
	Account        string `json:"account"`
	Currency       string `json:"currency"`
	BalanceMinor   int64  `json:"balance_minor"` // == PostedMinor (Day 1 field)
	PostedMinor    int64  `json:"posted_minor"`
	HeldMinor      int64  `json:"held_minor"`
	AvailableMinor int64  `json:"available_minor"`
}

type ReserveHoldRequest struct {
	IdempotencyKey string     `json:"idempotency_key"`
	Account        string     `json:"account"`
	Destination    string     `json:"destination"`
	AmountMinor    int64      `json:"amount_minor"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

type CaptureHoldRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	// AmountMinor 0 captures the full hold; a smaller amount is a
	// partial capture and releases the remainder.
	AmountMinor int64 `json:"amount_minor,omitempty"`
}

type Hold struct {
	ID                   string     `json:"id"`
	Account              string     `json:"account"`
	Destination          string     `json:"destination"`
	AmountMinor          int64      `json:"amount_minor"`
	CapturedAmountMinor  int64      `json:"captured_amount_minor"`
	Currency             string     `json:"currency"`
	State                string     `json:"state"` // active|captured|released|expired
	CreatedAt            time.Time  `json:"created_at"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
	SettledAt            *time.Time `json:"settled_at,omitempty"`
	CaptureTransactionID string     `json:"capture_transaction_id,omitempty"`
	Duplicate            bool       `json:"duplicate"`
}

type ReverseTransactionRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	// AmountMinor 0 refunds everything that remains.
	AmountMinor int64  `json:"amount_minor,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type Reversal struct {
	ID                       string    `json:"id"`
	OriginalTransactionID    string    `json:"original_transaction_id"`
	TransactionID            string    `json:"transaction_id"`
	AmountMinor              int64     `json:"amount_minor"`
	Currency                 string    `json:"currency"`
	Entries                  []Entry   `json:"entries"`
	OriginalAmountMinor      int64     `json:"original_amount_minor"`
	RefundedAmountMinor      int64     `json:"refunded_amount_minor"`
	RemainingRefundableMinor int64     `json:"remaining_refundable_minor"`
	Reason                   string    `json:"reason,omitempty"`
	CreatedAt                time.Time `json:"created_at"`
	Duplicate                bool      `json:"duplicate"`
}

type Transaction struct {
	ID                       string    `json:"id"`
	Currency                 string    `json:"currency"`
	Entries                  []Entry   `json:"entries"`
	CreatedAt                time.Time `json:"created_at"`
	OriginalAmountMinor      int64     `json:"original_amount_minor"`
	RefundedAmountMinor      int64     `json:"refunded_amount_minor"`
	RemainingRefundableMinor int64     `json:"remaining_refundable_minor"`
	IsReversal               bool      `json:"is_reversal"`
	ReversalID               string    `json:"reversal_id,omitempty"`
	ReversalOfTransactionID  string    `json:"reversal_of_transaction_id,omitempty"`
	Reversals                []struct {
		ID            string    `json:"id"`
		TransactionID string    `json:"transaction_id"`
		AmountMinor   int64     `json:"amount_minor"`
		Reason        string    `json:"reason,omitempty"`
		CreatedAt     time.Time `json:"created_at"`
	} `json:"reversals"`
}

// --- operations ---

// Health reports liveness (GET /healthz, no auth).
func (c *Client) Health(ctx context.Context) error {
	var out struct {
		Status string `json:"status"`
	}
	return c.do(ctx, http.MethodGet, "/healthz", nil, true, false, &out)
}

// OpenAccount creates an account. Not retried (see package docs);
// a duplicate returns APIError code "account_exists".
func (c *Client) OpenAccount(ctx context.Context, id, currency string) (*Account, error) {
	var out Account
	err := c.do(ctx, http.MethodPost, "/v1/accounts",
		map[string]string{"id": id, "currency": currency},
		false, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PostTransaction posts a balanced double-entry transaction. If
// req.IdempotencyKey is empty one is generated for this call (and
// reused across its retries); pass your own key when the caller
// may retry the logical operation later.
func (c *Client) PostTransaction(ctx context.Context, req PostTransactionRequest) (*PostTransactionResponse, error) {
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = NewIdempotencyKey()
	}
	var out PostTransactionResponse
	err := c.do(ctx, http.MethodPost, "/v1/transactions", req, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Transfer is the common two-account payment: debit from, credit
// to, amountMinor in minor units. It is PostTransaction with the
// balanced pair built for you.
func (c *Client) Transfer(ctx context.Context, idempotencyKey, currency, from, to string, amountMinor int64) (*PostTransactionResponse, error) {
	return c.PostTransaction(ctx, PostTransactionRequest{
		IdempotencyKey: idempotencyKey,
		Currency:       currency,
		Entries: []Entry{
			{Account: from, Amount: -amountMinor},
			{Account: to, Amount: amountMinor},
		},
	})
}

// Balance reads posted/held/available for one account.
func (c *Client) Balance(ctx context.Context, accountID string) (*Balance, error) {
	var out Balance
	err := c.do(ctx, http.MethodGet,
		"/v1/accounts/"+url.PathEscape(accountID)+"/balance",
		nil, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReserveHold reserves funds (phase one of a two-phase payment).
func (c *Client) ReserveHold(ctx context.Context, req ReserveHoldRequest) (*Hold, error) {
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = NewIdempotencyKey()
	}
	var out Hold
	err := c.do(ctx, http.MethodPost, "/v1/holds", req, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CaptureHold captures all or part of a hold (phase two).
func (c *Client) CaptureHold(ctx context.Context, holdID string, req CaptureHoldRequest) (*Hold, error) {
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = NewIdempotencyKey()
	}
	var out Hold
	err := c.do(ctx, http.MethodPost,
		"/v1/holds/"+url.PathEscape(holdID)+"/capture", req, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReleaseHold releases a hold without moving money. The server
// defines release as idempotent, so it is retried like a keyed
// mutation.
func (c *Client) ReleaseHold(ctx context.Context, holdID string) (*Hold, error) {
	var out Hold
	err := c.do(ctx, http.MethodPost,
		"/v1/holds/"+url.PathEscape(holdID)+"/release",
		struct{}{}, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetHold reads one hold.
func (c *Client) GetHold(ctx context.Context, holdID string) (*Hold, error) {
	var out Hold
	err := c.do(ctx, http.MethodGet,
		"/v1/holds/"+url.PathEscape(holdID), nil, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReverseTransaction refunds all or part of a transaction as a new
// balanced reversing entry linked to the original.
func (c *Client) ReverseTransaction(ctx context.Context, transactionID string, req ReverseTransactionRequest) (*Reversal, error) {
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = NewIdempotencyKey()
	}
	var out Reversal
	err := c.do(ctx, http.MethodPost,
		"/v1/transactions/"+url.PathEscape(transactionID)+"/reversals",
		req, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTransaction reads a transaction plus its refund position.
func (c *Client) GetTransaction(ctx context.Context, transactionID string) (*Transaction, error) {
	var out Transaction
	err := c.do(ctx, http.MethodGet,
		"/v1/transactions/"+url.PathEscape(transactionID),
		nil, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetReversal reads one reversal plus the refund position.
func (c *Client) GetReversal(ctx context.Context, reversalID string) (*Reversal, error) {
	var out Reversal
	err := c.do(ctx, http.MethodGet,
		"/v1/reversals/"+url.PathEscape(reversalID), nil, true, true, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// do performs one logical call. retryable says replaying cannot
// double-apply (GET, keyed mutation, idempotent release); auth
// says send the API key (false only for /healthz).
func (c *Client) do(ctx context.Context, method, path string, body any, retryable, auth bool, out any) error {
	var payload []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("payledger: encode request: %w", err)
		}
		payload = encoded
	}
	attempts := 1
	if retryable {
		attempts = c.retry.MaxAttempts
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			delay := c.backoff(attempt - 1)
			if ra, ok := lastErr.(*retryAfterError); ok && ra.delay > 0 {
				delay = min(ra.delay, c.retry.MaxDelay)
			}
			if err := c.sleep(ctx, delay); err != nil {
				return err
			}
		}
		status, retryAfter, err := c.attempt(ctx, method, path, payload, auth, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == attempts || !retryableStatus(status, err) {
			if ra, ok := err.(*retryAfterError); ok {
				return ra.err
			}
			return err
		}
		if retryAfter > 0 {
			lastErr = &retryAfterError{err: err, delay: retryAfter}
		}
	}
	return lastErr
}

type retryAfterError struct {
	err   error
	delay time.Duration
}

func (e *retryAfterError) Error() string { return e.err.Error() }
func (e *retryAfterError) Unwrap() error { return e.err }

// retryableStatus: network failures (status 0), rate limiting and
// gateway-class 5xx. A plain 500 is not retried: it is a server
// bug report, and replaying a keyed mutation would be safe but
// pointless; 502/503/504 mean "not processed / try again".
func retryableStatus(status int, err error) bool {
	if status == 0 {
		return true
	}
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (c *Client) backoff(retry int) time.Duration {
	delay := c.retry.BaseDelay << (retry - 1)
	if delay > c.retry.MaxDelay || delay <= 0 {
		delay = c.retry.MaxDelay
	}
	// Full jitter on top of half the delay keeps synchronised
	// clients from retrying in lockstep.
	return delay/2 + c.jitter(delay/2)
}

func (c *Client) attempt(ctx context.Context, method, path string, payload []byte, auth bool, out any) (int, time.Duration, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return 0, 0, fmt.Errorf("payledger: build request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if auth && c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		return 0, 0, fmt.Errorf("payledger: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	// Ledger responses are small; cap reads so a broken endpoint
	// cannot stream unbounded data into the client.
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, 0, fmt.Errorf("payledger: read response: %w", err)
	}
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Error struct {
				Code      string `json:"code"`
				Message   string `json:"message"`
				RequestID string `json:"request_id"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &envelope) == nil && envelope.Error.Code != "" {
			return resp.StatusCode, retryAfter, &APIError{
				Status:    resp.StatusCode,
				Code:      envelope.Error.Code,
				Message:   envelope.Error.Message,
				RequestID: envelope.Error.RequestID,
			}
		}
		return resp.StatusCode, retryAfter, &APIError{
			Status:  resp.StatusCode,
			Code:    "unexpected_response",
			Message: strings.TrimSpace(string(data)),
		}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, 0,
				fmt.Errorf("payledger: decode response: %w", err)
		}
	}
	return resp.StatusCode, 0, nil
}

func parseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}
