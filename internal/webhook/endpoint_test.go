package webhook

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bashmohandes-ahmed/payledger/internal/outbox"
)

func validEndpoint() Endpoint {
	return Endpoint{
		ID:      "checkout",
		URL:     "https://hooks.example.com/payledger",
		Secret:  []byte("whsec_endpoint_test"),
		Enabled: true,
	}
}

func TestEndpointValidateAcceptsHTTPSAndLoopbackHTTP(t *testing.T) {
	for _, rawURL := range []string{
		"https://hooks.example.com/payledger",
		"https://hooks.example.com:8443/payledger?tenant=acme",
		"http://localhost:8090/webhooks/payledger", // local dev receiver
		"http://127.0.0.1:8090/webhooks/payledger",
		"http://[::1]:8090/webhooks/payledger",
	} {
		ep := validEndpoint()
		ep.URL = rawURL
		if err := ep.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", rawURL, err)
		}
	}
}

func TestEndpointValidateRejectsUnsafeURLs(t *testing.T) {
	cases := []struct {
		url  string
		want error
	}{
		{"", ErrInvalidEndpointURL},
		{"hooks.example.com/payledger", ErrInvalidEndpointURL},              // not absolute
		{"/webhooks/payledger", ErrInvalidEndpointURL},                      // no host
		{"ftp://hooks.example.com/payledger", ErrInvalidEndpointURL},        // scheme
		{"https://user:pass@hooks.example.com/hook", ErrInvalidEndpointURL}, // userinfo
		{"https://hooks.example.com/hook#section", ErrInvalidEndpointURL},   // fragment
		{"https://hooks.example.com:99999/hook", ErrInvalidEndpointURL},     // port range
		{"http://hooks.example.com/payledger", ErrInsecureEndpointURL},      // cleartext
		{"http://192.168.1.10:8090/hook", ErrInsecureEndpointURL},           // LAN is not loopback
	}
	for _, tc := range cases {
		ep := validEndpoint()
		ep.URL = tc.url
		err := ep.Validate()
		if !errors.Is(err, tc.want) {
			t.Errorf("Validate(%q) = %v, want %v", tc.url, err, tc.want)
		}
		// Errors land in logs; they must not echo the URL back.
		if err != nil && tc.url != "" && strings.Contains(err.Error(), tc.url) {
			t.Errorf("Validate(%q) error echoes the URL: %v", tc.url, err)
		}
	}
}

func TestEndpointValidateRejectsEmptySecretAndBadFilter(t *testing.T) {
	ep := validEndpoint()
	ep.Secret = nil
	if err := ep.Validate(); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("empty secret: err = %v, want ErrEmptySecret", err)
	}

	ep = validEndpoint()
	ep.EventTypes = []outbox.EventType{"transacton_posted"} // typo
	if err := ep.Validate(); err == nil {
		t.Fatal("unknown event type in filter should fail validation")
	}

	ep = validEndpoint()
	ep.ID = "has spaces"
	if err := ep.Validate(); !errors.Is(err, ErrInvalidEndpointID) {
		t.Fatalf("bad id: err = %v, want ErrInvalidEndpointID", err)
	}

	ep = validEndpoint()
	ep.SecretRef = "vault: has spaces"
	if err := ep.Validate(); err == nil {
		t.Fatal("secret reference with whitespace should fail validation")
	}
}

func TestEndpointWantsFilterSemantics(t *testing.T) {
	all := validEndpoint() // empty filter = every type
	for _, typ := range []outbox.EventType{
		outbox.EventAccountOpened, outbox.EventTransactionPosted,
		outbox.EventHoldReserved, outbox.EventTransactionReversed,
	} {
		if !all.Wants(typ) {
			t.Errorf("empty filter should want %s", typ)
		}
	}

	only := validEndpoint()
	only.EventTypes = []outbox.EventType{outbox.EventTransactionPosted, outbox.EventTransactionReversed}
	if !only.Wants(outbox.EventTransactionPosted) || only.Wants(outbox.EventHoldReserved) {
		t.Fatal("non-empty filter should match exactly the listed types")
	}

	disabled := validEndpoint()
	disabled.Enabled = false
	if disabled.Wants(outbox.EventTransactionPosted) {
		t.Fatal("disabled endpoint must want nothing, even with an empty filter")
	}
}

func TestEndpointStringNeverLeaksSecret(t *testing.T) {
	ep := validEndpoint()
	ep.Secret = []byte("whsec_do_not_print_me")
	for _, rendered := range []string{
		ep.String(),
		fmt.Sprintf("%v", ep),
		fmt.Sprintf("%+v", ep),
		fmt.Sprintf("%#v", ep),
	} {
		if strings.Contains(rendered, "do_not_print_me") {
			t.Fatalf("rendered endpoint leaks secret: %s", rendered)
		}
	}
}
