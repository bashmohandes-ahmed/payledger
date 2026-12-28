package apimiddleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The structured shape is the client contract: code, message and
// the same request ID the response header carries.
func TestWriteErrorShape(t *testing.T) {
	handler := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, http.StatusTeapot, "teapot", "short and stout")
	}))
	req := httptest.NewRequest("GET", "/v1/accounts", nil)
	req.Header.Set(HeaderRequestID, "client-req-1234")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type = %q", ct)
	}
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad JSON %q: %v", rec.Body.String(), err)
	}
	if body.Error.Code != "teapot" || body.Error.Message != "short and stout" {
		t.Fatalf("body = %+v", body.Error)
	}
	if body.Error.RequestID != "client-req-1234" ||
		rec.Header().Get(HeaderRequestID) != "client-req-1234" {
		t.Fatalf("request id body=%q header=%q", body.Error.RequestID, rec.Header().Get(HeaderRequestID))
	}
}
