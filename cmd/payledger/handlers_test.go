package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// End-to-end hold flow over HTTP against the in-memory ledger:
// fund, reserve, read balances, partial capture, conflicts.
func TestHoldEndpoints(t *testing.T) {
	svc := journalService{l: ledger.New()}
	mux := newMux(svc)

	call := func(method, path, body string) (int, map[string]any) {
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
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: bad JSON %q: %v", method, path, rec.Body.String(), err)
		}
		return rec.Code, out
	}

	for _, id := range []string{"external", "alice", "bob"} {
		if code, _ := call("POST", "/v1/accounts", `{"id":"`+id+`","currency":"EUR"}`); code != 201 {
			t.Fatalf("open %s: %d", id, code)
		}
	}
	if code, _ := call("POST", "/v1/transactions",
		`{"idempotency_key":"fund-1","currency":"EUR","entries":[
			{"account":"external","amount":-10000},{"account":"alice","amount":10000}]}`); code != 201 {
		t.Fatalf("fund: %d", code)
	}

	code, hold := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-1","account":"alice","destination":"bob","amount_minor":4000}`)
	if code != 201 || hold["state"] != "active" || hold["amount_minor"] != float64(4000) {
		t.Fatalf("reserve: %d %+v", code, hold)
	}
	holdID, _ := hold["id"].(string)
	if holdID == "" {
		t.Fatalf("reserve returned no hold id: %+v", hold)
	}
	// Idempotent reserve retry: same hold, duplicate flagged.
	code, again := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-1","account":"alice","destination":"bob","amount_minor":4000}`)
	if code != 201 || again["id"] != holdID || again["duplicate"] != true {
		t.Fatalf("reserve retry: %d %+v", code, again)
	}
	// Over-reserving against available (6000) is a 422.
	if code, _ := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-2","account":"alice","destination":"bob","amount_minor":6001}`); code != 422 {
		t.Fatalf("over-reserve status = %d, want 422", code)
	}

	code, bal := call("GET", "/v1/accounts/alice/balance", "")
	if code != 200 || bal["posted_minor"] != float64(10000) ||
		bal["held_minor"] != float64(4000) || bal["available_minor"] != float64(6000) ||
		bal["balance_minor"] != float64(10000) {
		t.Fatalf("alice balance: %d %+v", code, bal)
	}

	// Partial capture 1500 of 4000; remainder released.
	code, captured := call("POST", "/v1/holds/"+holdID+"/capture",
		`{"idempotency_key":"cap-1","amount_minor":1500}`)
	if code != 201 || captured["state"] != "captured" ||
		captured["captured_amount_minor"] != float64(1500) ||
		captured["capture_transaction_id"] == nil {
		t.Fatalf("capture: %d %+v", code, captured)
	}
	code, bal = call("GET", "/v1/accounts/alice/balance", "")
	if bal["posted_minor"] != float64(8500) || bal["held_minor"] != float64(0) ||
		bal["available_minor"] != float64(8500) {
		t.Fatalf("alice after partial capture: %+v", bal)
	}
	if _, bal = call("GET", "/v1/accounts/bob/balance", ""); bal["posted_minor"] != float64(1500) {
		t.Fatalf("bob after capture: %+v", bal)
	}
	// Capture retry same key: duplicate; different key: 409 conflict.
	code, dup := call("POST", "/v1/holds/"+holdID+"/capture",
		`{"idempotency_key":"cap-1","amount_minor":1500}`)
	if code != 201 || dup["duplicate"] != true {
		t.Fatalf("capture retry: %d %+v", code, dup)
	}
	if code, _ := call("POST", "/v1/holds/"+holdID+"/capture",
		`{"idempotency_key":"cap-2"}`); code != 409 {
		t.Fatalf("second capture status = %d, want 409", code)
	}
	if code, _ := call("POST", "/v1/holds/"+holdID+"/release", ""); code != 409 {
		t.Fatalf("release after capture status = %d, want 409", code)
	}

	// Release flow + idempotent re-release.
	_, hold2 := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-3","account":"alice","destination":"bob","amount_minor":1000}`)
	hold2ID, _ := hold2["id"].(string)
	code, released := call("POST", "/v1/holds/"+hold2ID+"/release", "")
	if code != 200 || released["state"] != "released" {
		t.Fatalf("release: %d %+v", code, released)
	}
	code, released = call("POST", "/v1/holds/"+hold2ID+"/release", "")
	if code != 200 || released["duplicate"] != true {
		t.Fatalf("re-release: %d %+v", code, released)
	}
	code, got := call("GET", "/v1/holds/"+hold2ID, "")
	if code != 200 || got["state"] != "released" {
		t.Fatalf("get hold: %d %+v", code, got)
	}

	// Not-found and validation statuses.
	if code, _ := call("GET", "/v1/holds/hold_nope", ""); code != 404 {
		t.Fatalf("unknown hold status = %d, want 404", code)
	}
	if code, _ := call("GET", "/v1/accounts/ghost/balance", ""); code != 404 {
		t.Fatalf("unknown account status = %d, want 404", code)
	}
	if code, _ := call("POST", "/v1/holds",
		`{"idempotency_key":"auth-4","account":"alice","destination":"bob","amount_minor":1,"expires_at":"tomorrow"}`); code != 422 {
		t.Fatalf("bad expires_at status = %d, want 422", code)
	}
	if code, _ := call("POST", "/v1/holds/"+hold2ID+"/capture", `{}`); code != 422 {
		t.Fatalf("capture without key status = %d, want 422", code)
	}
}
