package apimiddleware

import (
	"strings"
	"testing"
)

func envOf(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// Fail-safe: no keys and no explicit dev opt-in refuses to start,
// naming both ways out. A forgotten env var must never silently
// serve money movement unauthenticated.
func TestLoadConfigRefusesNoKeysByDefault(t *testing.T) {
	_, err := LoadConfig(envOf(nil))
	if err == nil {
		t.Fatal("expected startup refusal with no keys configured")
	}
	for _, want := range []string{EnvAPIKeys, EnvAllowUnauthenticated} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should name %s: %v", want, err)
		}
	}
}

func TestLoadConfigDevModeOptIn(t *testing.T) {
	cfg, err := LoadConfig(envOf(map[string]string{EnvAllowUnauthenticated: "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthEnabled() {
		t.Fatal("dev mode should have auth disabled")
	}
	if !strings.Contains(cfg.Summary(), "WARNING") {
		t.Fatalf("summary should warn loudly: %q", cfg.Summary())
	}
	if cfg.RateLimitRPS != DefaultRateLimitRPS || cfg.RateLimitBurst != 100 {
		t.Fatalf("rate defaults = %v rps burst %d", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}
}

func TestLoadConfigKeysWinOverDevOptIn(t *testing.T) {
	cfg, err := LoadConfig(envOf(map[string]string{
		EnvAPIKeys:              "checkout:" + testKeyCheckout,
		EnvAllowUnauthenticated: "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AuthEnabled() {
		t.Fatal("configured keys must enforce auth even if dev opt-in is set")
	}
	summary := cfg.Summary()
	if strings.Contains(summary, testKeyCheckout) {
		t.Fatalf("summary leaks key material: %q", summary)
	}
	if !strings.Contains(summary, "checkout") {
		t.Fatalf("summary should name labels: %q", summary)
	}
}

func TestLoadConfigRateLimits(t *testing.T) {
	cfg, err := LoadConfig(envOf(map[string]string{
		EnvAPIKeys:        "checkout:" + testKeyCheckout,
		EnvRateLimitRPS:   "2.5",
		EnvRateLimitBurst: "10",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RateLimitRPS != 2.5 || cfg.RateLimitBurst != 10 {
		t.Fatalf("rate = %v/%d", cfg.RateLimitRPS, cfg.RateLimitBurst)
	}

	// Burst defaults to ceil(RPS); 0 RPS disables limiting.
	cfg, err = LoadConfig(envOf(map[string]string{
		EnvAllowUnauthenticated: "yes",
		EnvRateLimitRPS:         "2.5",
	}))
	if err != nil || cfg.RateLimitBurst != 3 {
		t.Fatalf("burst default = %d err=%v", cfg.RateLimitBurst, err)
	}
	cfg, err = LoadConfig(envOf(map[string]string{
		EnvAllowUnauthenticated: "on",
		EnvRateLimitRPS:         "0",
	}))
	if err != nil || cfg.RateLimitRPS != 0 {
		t.Fatalf("disabled rate = %v err=%v", cfg.RateLimitRPS, err)
	}
	if !strings.Contains(cfg.Summary(), "rate limiting disabled") {
		t.Fatalf("summary = %q", cfg.Summary())
	}
}

func TestLoadConfigRejectsBadValues(t *testing.T) {
	cases := map[string]map[string]string{
		"bad bool":   {EnvAllowUnauthenticated: "maybe"},
		"negative":   {EnvAllowUnauthenticated: "1", EnvRateLimitRPS: "-5"},
		"nan":        {EnvAllowUnauthenticated: "1", EnvRateLimitRPS: "NaN"},
		"inf":        {EnvAllowUnauthenticated: "1", EnvRateLimitRPS: "+Inf"},
		"burst zero": {EnvAllowUnauthenticated: "1", EnvRateLimitBurst: "0"},
		"burst text": {EnvAllowUnauthenticated: "1", EnvRateLimitBurst: "many"},
		"short key":  {EnvAPIKeys: "checkout:short"},
	}
	for name, vars := range cases {
		if _, err := LoadConfig(envOf(vars)); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}
