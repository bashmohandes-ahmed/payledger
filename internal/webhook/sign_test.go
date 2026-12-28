package webhook

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	testSecret  = []byte("whsec_test_secret")
	testPayload = []byte(`{"id":"evt_1","type":"transaction.posted"}`)
	testTime    = time.Unix(1767225600, 0)
)

func TestSignVerifyRoundTrip(t *testing.T) {
	header, err := Sign(testSecret, testTime, testPayload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(header, "t=1767225600,v1=") {
		t.Fatalf("unexpected header shape: %q", header)
	}
	if err := Verify(testSecret, header, testPayload, testTime, 0); err != nil {
		t.Fatalf("round trip failed: %v", err)
	}
}

func TestVerifyRejectsTamperedPayload(t *testing.T) {
	header, _ := Sign(testSecret, testTime, testPayload)
	tampered := []byte(`{"id":"evt_1","type":"transaction.posted","amount":999999}`)
	if err := Verify(testSecret, header, tampered, testTime, 0); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("want ErrSignatureMismatch, got %v", err)
	}
}

func TestVerifyRejectsWrongSecret(t *testing.T) {
	header, _ := Sign(testSecret, testTime, testPayload)
	if err := Verify([]byte("whsec_other"), header, testPayload, testTime, 0); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("want ErrSignatureMismatch, got %v", err)
	}
}

func TestVerifyRejectsStaleAndFutureTimestamps(t *testing.T) {
	header, _ := Sign(testSecret, testTime, testPayload)
	for _, now := range []time.Time{
		testTime.Add(DefaultTolerance + time.Second),
		testTime.Add(-DefaultTolerance - time.Second),
	} {
		if err := Verify(testSecret, header, testPayload, now, 0); !errors.Is(err, ErrStaleTimestamp) {
			t.Fatalf("now=%v: want ErrStaleTimestamp, got %v", now, err)
		}
	}
	// Exactly at the edge of the window still verifies.
	if err := Verify(testSecret, header, testPayload, testTime.Add(DefaultTolerance), 0); err != nil {
		t.Fatalf("edge of window should verify: %v", err)
	}
}

func TestTimestampCannotBeRedated(t *testing.T) {
	// Rewriting t to "now" must break the signature, because t is
	// inside the signed bytes.
	header, _ := Sign(testSecret, testTime, testPayload)
	redated := strings.Replace(header, "t=1767225600", "t=1767225900", 1)
	later := testTime.Add(300 * time.Second)
	if err := Verify(testSecret, redated, testPayload, later, 0); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("want ErrSignatureMismatch, got %v", err)
	}
}

func TestVerifyAcceptsAnyV1ForSecretRotation(t *testing.T) {
	oldHeader, _ := Sign([]byte("whsec_old"), testTime, testPayload)
	newHeader, _ := Sign([]byte("whsec_new"), testTime, testPayload)
	// Sender signs with both secrets during rotation: t=...,v1=old,v1=new
	combined := oldHeader + strings.TrimPrefix(newHeader, "t=1767225600")
	for _, secret := range [][]byte{[]byte("whsec_old"), []byte("whsec_new")} {
		if err := Verify(secret, combined, testPayload, testTime, 0); err != nil {
			t.Fatalf("secret %q should verify combined header: %v", secret, err)
		}
	}
}

func TestVerifyIgnoresUnknownKeys(t *testing.T) {
	header, _ := Sign(testSecret, testTime, testPayload)
	if err := Verify(testSecret, header+",v2=abcd", testPayload, testTime, 0); err != nil {
		t.Fatalf("future scheme key should not break verification: %v", err)
	}
}

func TestMalformedHeaders(t *testing.T) {
	for _, header := range []string{
		"",
		"v1=" + strings.Repeat("ab", 32),        // no timestamp
		"t=1767225600",                          // no signature
		"t=soon,v1=" + strings.Repeat("ab", 32), // bad timestamp
		"t=1767225600,v1=nothex",                // bad hex
		"t=1767225600,v1=abcd",                  // wrong length
		"garbage",                               // no key=value
	} {
		if err := Verify(testSecret, header, testPayload, testTime, 0); !errors.Is(err, ErrMalformedHeader) {
			t.Fatalf("header %q: want ErrMalformedHeader, got %v", header, err)
		}
	}
}

func TestEmptySecretIsAnError(t *testing.T) {
	if _, err := Sign(nil, testTime, testPayload); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("Sign: want ErrEmptySecret, got %v", err)
	}
	header, _ := Sign(testSecret, testTime, testPayload)
	if err := Verify(nil, header, testPayload, testTime, 0); !errors.Is(err, ErrEmptySecret) {
		t.Fatalf("Verify: want ErrEmptySecret, got %v", err)
	}
}
