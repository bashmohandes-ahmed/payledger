package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// End-to-end refund flow over HTTP against the in-memory ledger:
// pay, partial refund, retry/conflict, refund position reads,
// full-remaining refund, and the error statuses.
func TestReversalEndpoints(t *testing.T) {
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
	code, pay := call("POST", "/v1/transactions",
		`{"idempotency_key":"pay-1","currency":"EUR","entries":[
			{"account":"alice","amount":-4000},{"account":"bob","amount":4000}]}`)
	if code != 201 {
		t.Fatalf("pay: %d %+v", code, pay)
	}
	payID, _ := pay["id"].(string)
	if payID == "" {
		t.Fatalf("pay returned no id: %+v", pay)
	}

	// Partial refund of 1500 with a reason.
	code, reversal := call("POST", "/v1/transactions/"+payID+"/reversals",
		`{"idempotency_key":"refund-1","amount_minor":1500,"reason":"item returned"}`)
	if code != 201 || reversal["amount_minor"] != float64(1500) ||
		reversal["original_transaction_id"] != payID ||
		reversal["original_amount_minor"] != float64(4000) ||
		reversal["refunded_amount_minor"] != float64(1500) ||
		reversal["remaining_refundable_minor"] != float64(2500) ||
		reversal["reason"] != "item returned" || reversal["duplicate"] != false {
		t.Fatalf("partial refund: %d %+v", code, reversal)
	}
	reversalID, _ := reversal["id"].(string)
	reversingTxID, _ := reversal["transaction_id"].(string)
	if reversalID == "" || reversingTxID == "" {
		t.Fatalf("refund returned no ids: %+v", reversal)
	}
	if _, bal := call("GET", "/v1/accounts/bob/balance", ""); bal["posted_minor"] != float64(2500) {
		t.Fatalf("bob after partial refund: %+v", bal)
	}

	// Idempotent retry: same reversal, duplicate flagged, no money.
	code, again := call("POST", "/v1/transactions/"+payID+"/reversals",
		`{"idempotency_key":"refund-1","amount_minor":1500,"reason":"item returned"}`)
	if code != 201 || again["id"] != reversalID || again["duplicate"] != true {
		t.Fatalf("refund retry: %d %+v", code, again)
	}
	// Same key, different amount: 409 conflict.
	if code, _ := call("POST", "/v1/transactions/"+payID+"/reversals",
		`{"idempotency_key":"refund-1","amount_minor":999,"reason":"item returned"}`); code != 409 {
		t.Fatalf("key conflict status = %d, want 409", code)
	}
	// Over-refund past what remains: 422.
	if code, _ := call("POST", "/v1/transactions/"+payID+"/reversals",
		`{"idempotency_key":"refund-2","amount_minor":2501}`); code != 422 {
		t.Fatalf("over-refund status = %d, want 422", code)
	}
	// Reversing the reversal itself: 409.
	if code, _ := call("POST", "/v1/transactions/"+reversingTxID+"/reversals",
		`{"idempotency_key":"undo","amount_minor":1500}`); code != 409 {
		t.Fatalf("reverse-of-reversal status = %d, want 409", code)
	}

	// Read the original's refund position and the reversal itself.
	code, txView := call("GET", "/v1/transactions/"+payID, "")
	if code != 200 || txView["is_reversal"] != false ||
		txView["refunded_amount_minor"] != float64(1500) ||
		txView["remaining_refundable_minor"] != float64(2500) {
		t.Fatalf("original view: %d %+v", code, txView)
	}
	if refunds, _ := txView["reversals"].([]any); len(refunds) != 1 {
		t.Fatalf("original reversals = %+v, want 1", txView["reversals"])
	}
	code, revView := call("GET", "/v1/reversals/"+reversalID, "")
	if code != 200 || revView["id"] != reversalID || revView["duplicate"] != false {
		t.Fatalf("reversal view: %d %+v", code, revView)
	}
	code, reversingView := call("GET", "/v1/transactions/"+reversingTxID, "")
	if code != 200 || reversingView["is_reversal"] != true ||
		reversingView["reversal_of_transaction_id"] != payID {
		t.Fatalf("reversing tx view: %d %+v", code, reversingView)
	}

	// Refund the remainder by omitting the amount.
	code, rest := call("POST", "/v1/transactions/"+payID+"/reversals",
		`{"idempotency_key":"refund-3"}`)
	if code != 201 || rest["amount_minor"] != float64(2500) ||
		rest["remaining_refundable_minor"] != float64(0) {
		t.Fatalf("full-remaining refund: %d %+v", code, rest)
	}
	if _, bal := call("GET", "/v1/accounts/alice/balance", ""); bal["posted_minor"] != float64(10000) {
		t.Fatalf("alice after full refund: %+v", bal)
	}
	// Nothing remains: a further refund is 422.
	if code, _ := call("POST", "/v1/transactions/"+payID+"/reversals",
		`{"idempotency_key":"refund-4","amount_minor":1}`); code != 422 {
		t.Fatalf("refund after full status = %d, want 422", code)
	}

	// Not-found and validation statuses.
	if code, _ := call("POST", "/v1/transactions/tx_nope/reversals",
		`{"idempotency_key":"r","amount_minor":1}`); code != 404 {
		t.Fatalf("refund unknown tx status = %d, want 404", code)
	}
	if code, _ := call("GET", "/v1/transactions/tx_nope", ""); code != 404 {
		t.Fatalf("unknown tx status = %d, want 404", code)
	}
	if code, _ := call("GET", "/v1/reversals/rev_nope", ""); code != 404 {
		t.Fatalf("unknown reversal status = %d, want 404", code)
	}
	if code, _ := call("POST", "/v1/transactions/"+payID+"/reversals", `{}`); code != 422 {
		t.Fatalf("refund without key status = %d, want 422", code)
	}
}
