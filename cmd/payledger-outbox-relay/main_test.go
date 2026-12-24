package main

import "testing"

func envWith(pairs map[string]string) func(string) string {
	return func(k string) string { return pairs[k] }
}

func TestParseOptionsRequiresDatabaseURL(t *testing.T) {
	// Journal/in-memory mode has no outbox; the relay must say so
	// instead of idling as if it were delivering.
	if _, err := parseOptions(nil, envWith(nil)); err == nil {
		t.Fatal("missing PAYLEDGER_DATABASE_URL should fail")
	}
}

func TestParseOptionsDefaultsAndHTTP(t *testing.T) {
	env := envWith(map[string]string{"PAYLEDGER_DATABASE_URL": "postgres://localhost/payledger"})
	o, err := parseOptions(nil, env)
	if err != nil {
		t.Fatal(err)
	}
	if o.publisher != "log" || o.owner == "" || o.batch != 50 || o.maxAttempts != 8 {
		t.Fatalf("defaults = %+v", o)
	}
	if _, err := parseOptions([]string{"-publisher", "http"}, env); err == nil {
		t.Fatal("http publisher without -url should fail")
	}
	o, err = parseOptions([]string{"-publisher", "http", "-url", "https://consumer.example/events", "-once"}, env)
	if err != nil || !o.once {
		t.Fatalf("http once = %+v, %v", o, err)
	}
}

func TestParseOptionsRejectsBadCombos(t *testing.T) {
	env := envWith(map[string]string{"PAYLEDGER_DATABASE_URL": "postgres://localhost/payledger"})
	for _, args := range [][]string{
		{"-publisher", "kafka"},
		{"-stats", "-once"},
		{"-requeue", "evt_1", "-dead-letters"},
		{"-lease", "1s", "-timeout", "1m"},
		{"-backoff-base", "1m", "-backoff-max", "1s"},
		{"extra-arg"},
	} {
		if _, err := parseOptions(args, env); err == nil {
			t.Errorf("args %v should fail validation", args)
		}
	}
}
