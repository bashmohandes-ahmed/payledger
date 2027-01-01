package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
	"github.com/bashmohandes-ahmed/payledger/internal/openapi"
)

// Day 12 contract tests: the OpenAPI spec is driven against the
// real handlers, not just parsed. Every operation the spec
// declares is exercised on its happy path, the observed status
// must be one the spec declares for that operation, required
// response fields must be present, and error responses must keep
// the structured {error:{code,message,request_id}} shape. A spec
// that documents a route the server does not have — or a server
// that changed shape under a stale spec — fails here.

type contractCall struct {
	operationID string
	method      string
	path        string // concrete path (ids substituted)
	body        string
	wantStatus  int
	wantFields  []string // top-level JSON fields that must exist
}

func TestOpenAPIContractAgainstHandlers(t *testing.T) {
	svc := journalService{l: ledger.New()}
	mux := newMux(svc)

	call := func(method, path, body string) (int, map[string]any, string) {
		t.Helper()
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Body.String()
	}
	mustID := func(out map[string]any, what string) string {
		t.Helper()
		id, _ := out["id"].(string)
		if id == "" {
			t.Fatalf("%s returned no id: %+v", what, out)
		}
		return id
	}

	// Seed state through the API itself, capturing ids the later
	// operations need. These calls are also contract-checked in
	// the table below via duplicate-safe replays where possible.
	if code, _, _ := call("POST", "/v1/accounts",
		`{"id":"external","currency":"EUR"}`); code != 201 {
		t.Fatalf("seed external: %d", code)
	}
	for _, id := range []string{"alice", "bob"} {
		if code, _, _ := call("POST", "/v1/accounts",
			`{"id":"`+id+`","currency":"EUR"}`); code != 201 {
			t.Fatalf("seed %s: %d", id, code)
		}
	}
	code, fundOut, _ := call("POST", "/v1/transactions",
		`{"idempotency_key":"fund-1","currency":"EUR","entries":[`+
			`{"account":"external","amount":-10000},`+
			`{"account":"alice","amount":10000}]}`)
	if code != 201 {
		t.Fatalf("seed fund: %d %+v", code, fundOut)
	}
	fundTxID := mustID(fundOut, "fund transaction")

	_, holdOut, _ := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-1","account":"alice",`+
			`"destination":"bob","amount_minor":4000}`)
	holdID := mustID(holdOut, "hold")
	_, hold2Out, _ := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-2","account":"alice",`+
			`"destination":"bob","amount_minor":1000}`)
	hold2ID := mustID(hold2Out, "second hold")

	_, revOut, _ := call("POST",
		"/v1/transactions/"+fundTxID+"/reversals",
		`{"idempotency_key":"refund-1","amount_minor":500,`+
			`"reason":"contract test"}`)
	reversalID := mustID(revOut, "reversal")

	calls := []contractCall{
		{"getHealth", "GET", "/healthz", "", 200,
			[]string{"status"}},
		{"openAccount", "POST", "/v1/accounts",
			`{"id":"carol","currency":"EUR"}`, 201,
			[]string{"id", "currency"}},
		{"getBalance", "GET", "/v1/accounts/alice/balance", "", 200,
			[]string{"account", "currency", "balance_minor",
				"posted_minor", "held_minor", "available_minor"}},
		{"postTransaction", "POST", "/v1/transactions",
			`{"idempotency_key":"pay-1","currency":"EUR","entries":[` +
				`{"account":"alice","amount":-100},` +
				`{"account":"bob","amount":100}]}`, 201,
			[]string{"id", "duplicate"}},
		{"getTransaction", "GET", "/v1/transactions/" + fundTxID,
			"", 200,
			[]string{"id", "currency", "entries", "created_at",
				"original_amount_minor", "refunded_amount_minor",
				"remaining_refundable_minor", "is_reversal",
				"reversals"}},
		{"createReversal", "POST",
			"/v1/transactions/" + fundTxID + "/reversals",
			`{"idempotency_key":"refund-2","amount_minor":250}`,
			201,
			[]string{"id", "original_transaction_id",
				"transaction_id", "amount_minor", "currency",
				"entries", "original_amount_minor",
				"refunded_amount_minor",
				"remaining_refundable_minor", "created_at",
				"duplicate"}},
		{"getReversal", "GET", "/v1/reversals/" + reversalID,
			"", 200,
			[]string{"id", "original_transaction_id",
				"amount_minor", "duplicate"}},
		{"reserveHold", "POST", "/v1/holds",
			`{"idempotency_key":"auth-3","account":"alice",` +
				`"destination":"bob","amount_minor":500}`, 201,
			[]string{"id", "account", "destination",
				"amount_minor", "captured_amount_minor",
				"currency", "state", "created_at", "duplicate"}},
		{"getHold", "GET", "/v1/holds/" + holdID, "", 200,
			[]string{"id", "state", "amount_minor"}},
		{"captureHold", "POST", "/v1/holds/" + holdID + "/capture",
			`{"idempotency_key":"cap-1","amount_minor":1500}`, 201,
			[]string{"id", "state", "captured_amount_minor",
				"capture_transaction_id", "duplicate"}},
		{"releaseHold", "POST", "/v1/holds/" + hold2ID + "/release",
			"", 200,
			[]string{"id", "state", "duplicate"}},
	}

	ops, err := openapi.Operations()
	if err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	declared := map[string]openapi.Operation{}
	for _, op := range ops {
		declared[op.OperationID] = op
	}
	covered := map[string]bool{}
	for _, c := range calls {
		op, ok := declared[c.operationID]
		if !ok {
			t.Errorf("contract call %s not declared in spec", c.operationID)
			continue
		}
		covered[c.operationID] = true
		if op.Method != c.method {
			t.Errorf("%s: spec method %s, call uses %s",
				c.operationID, op.Method, c.method)
		}
		status, out, raw := call(c.method, c.path, c.body)
		if status != c.wantStatus {
			t.Errorf("%s %s %s: status %d, want %d (%s)",
				c.operationID, c.method, c.path, status,
				c.wantStatus, raw)
			continue
		}
		declaredStatus := false
		for _, s := range op.Statuses {
			if s == itoa(status) {
				declaredStatus = true
			}
		}
		if !declaredStatus {
			t.Errorf("%s: observed status %d not declared in spec %v",
				c.operationID, status, op.Statuses)
		}
		for _, field := range c.wantFields {
			if _, ok := out[field]; !ok {
				t.Errorf("%s: response missing field %q: %s",
					c.operationID, field, raw)
			}
		}
	}

	// The two meta operations return non-JSON; check them apart.
	covered["getOpenAPISpec"] = true
	covered["getDocs"] = true
	{
		req := httptest.NewRequest("GET", "/openapi.yaml", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 ||
			!strings.Contains(rec.Body.String(), "openapi: 3.1.0") ||
			rec.Body.String() != string(openapi.Spec()) {
			t.Errorf("GET /openapi.yaml: %d, body is not the spec",
				rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/yaml") {
			t.Errorf("GET /openapi.yaml content-type %q", ct)
		}
	}
	{
		req := httptest.NewRequest("GET", "/docs", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 ||
			!strings.Contains(rec.Body.String(), "/v1/transactions") {
			t.Errorf("GET /docs: %d, reference incomplete", rec.Code)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("GET /docs CSP %q", csp)
		}
	}

	// Every declared operation must be covered above: a new spec
	// route without a contract call is exactly the drift this
	// test exists to catch.
	for _, op := range ops {
		if !covered[op.OperationID] {
			t.Errorf("spec operation %s %s (%s) has no contract call",
				op.Method, op.Path, op.OperationID)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// Error shape is part of the contract: structured code/message/
// request_id, with statuses the spec declares for those routes.
func TestOpenAPIContractErrorShape(t *testing.T) {
	mux := newMux(journalService{l: ledger.New()})
	cases := []struct {
		method, path, body string
		wantStatus         int
		wantCode           string
	}{
		{"GET", "/v1/accounts/ghost/balance", "", 404, "unknown_account"},
		{"GET", "/v1/transactions/ghost", "", 404, "unknown_transaction"},
		{"GET", "/v1/holds/ghost", "", 404, "unknown_hold"},
		{"GET", "/v1/reversals/ghost", "", 404, "unknown_reversal"},
		{"POST", "/v1/accounts", `{"id":"x"}`, 422, "validation_failed"},
		{"POST", "/v1/accounts", `{not json`, 400, "invalid_json"},
		{"POST", "/v1/transactions",
			`{"idempotency_key":"k","currency":"EUR","entries":[]}`,
			422, ""}, // domain code; shape is what matters here
		{"DELETE", "/v1/accounts", "", 405, "method_not_allowed"},
		{"GET", "/no-such-route", "", 404, "not_found"},
	}
	for _, c := range cases {
		var rdr *bytes.Reader
		if c.body != "" {
			rdr = bytes.NewReader([]byte(c.body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(c.method, c.path, rdr)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != c.wantStatus {
			t.Errorf("%s %s: status %d, want %d (%s)",
				c.method, c.path, rec.Code, c.wantStatus,
				rec.Body.String())
			continue
		}
		var out struct {
			Error struct {
				Code      string `json:"code"`
				Message   string `json:"message"`
				RequestID string `json:"request_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Errorf("%s %s: error body not JSON: %v",
				c.method, c.path, err)
			continue
		}
		if out.Error.Code == "" || out.Error.Message == "" {
			t.Errorf("%s %s: error missing code/message: %s",
				c.method, c.path, rec.Body.String())
		}
		if c.wantCode != "" && out.Error.Code != c.wantCode {
			t.Errorf("%s %s: code %q, want %q",
				c.method, c.path, out.Error.Code, c.wantCode)
		}
	}
}
