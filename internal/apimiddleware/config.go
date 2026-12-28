package apimiddleware

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Environment configuration for API hardening (Day 7):
//
//	PAYLEDGER_API_KEYS               "label:key,label2:key2" — required
//	                                 unless unauthenticated dev mode is
//	                                 explicitly opted into (below).
//	PAYLEDGER_ALLOW_UNAUTHENTICATED  "1"/"true"/"yes"/"on" runs with no
//	                                 auth at all. Local development only.
//	PAYLEDGER_RATE_LIMIT_RPS         sustained requests/second per key
//	                                 (default 100; 0 disables limiting).
//	PAYLEDGER_RATE_LIMIT_BURST       token-bucket size per key
//	                                 (default: ceil(RPS)).
const (
	EnvAPIKeys              = "PAYLEDGER_API_KEYS"
	EnvAllowUnauthenticated = "PAYLEDGER_ALLOW_UNAUTHENTICATED"
	EnvRateLimitRPS         = "PAYLEDGER_RATE_LIMIT_RPS"
	EnvRateLimitBurst       = "PAYLEDGER_RATE_LIMIT_BURST"

	DefaultRateLimitRPS = 100.0
)

// Config is the validated hardening configuration. Keys is nil
// exactly when AllowUnauthenticated is true and no keys were
// configured — the only unauthenticated state, and one the
// operator had to ask for by name.
type Config struct {
	Keys                 *KeyStore
	AllowUnauthenticated bool
	RateLimitRPS         float64 // 0 = rate limiting disabled
	RateLimitBurst       int
}

// AuthEnabled reports whether requests must carry an API key.
func (c Config) AuthEnabled() bool { return c.Keys != nil }

// Summary is a one-line, log-safe description of the config: key
// labels and limits, never key material.
func (c Config) Summary() string {
	var auth string
	if c.AuthEnabled() {
		auth = fmt.Sprintf("api keys required (%d configured, labels: %s)",
			c.Keys.Len(), strings.Join(c.Keys.Labels(), ", "))
		if c.AllowUnauthenticated {
			auth += "; PAYLEDGER_ALLOW_UNAUTHENTICATED ignored because keys are configured"
		}
	} else {
		auth = "WARNING: unauthenticated mode (PAYLEDGER_ALLOW_UNAUTHENTICATED) — local development only, never expose this port"
	}
	if c.RateLimitRPS == 0 {
		return auth + "; rate limiting disabled"
	}
	return fmt.Sprintf("%s; rate limit %g rps per key, burst %d", auth, c.RateLimitRPS, c.RateLimitBurst)
}

// LoadConfig reads and validates the hardening environment.
// getenv is injected so the rules are unit-testable, matching
// openService in cmd/payledger.
//
// Fail-safe rule: with no keys configured and no explicit dev
// opt-in, startup is refused. A ledger that silently serves money
// movement to anyone who can reach the port — because an env var
// was forgotten in a deploy — is the failure this prevents. The
// health endpoint stays open in every mode.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{RateLimitRPS: DefaultRateLimitRPS}

	allow, err := parseBoolEnv(EnvAllowUnauthenticated, getenv(EnvAllowUnauthenticated))
	if err != nil {
		return Config{}, err
	}
	cfg.AllowUnauthenticated = allow

	if raw := strings.TrimSpace(getenv(EnvAPIKeys)); raw != "" {
		keys, err := ParseAPIKeys(raw)
		if err != nil {
			return Config{}, err
		}
		cfg.Keys = keys
	} else if !allow {
		return Config{}, fmt.Errorf(
			"no API keys configured: set %s=\"label:key\" (generate a key with: openssl rand -hex 32), "+
				"or set %s=1 for unauthenticated local development only",
			EnvAPIKeys, EnvAllowUnauthenticated)
	}

	if raw := strings.TrimSpace(getenv(EnvRateLimitRPS)); raw != "" {
		rps, err := strconv.ParseFloat(raw, 64)
		if err != nil || rps < 0 || math.IsNaN(rps) || math.IsInf(rps, 0) {
			return Config{}, fmt.Errorf("%s must be a non-negative number (0 disables rate limiting), got %q", EnvRateLimitRPS, raw)
		}
		cfg.RateLimitRPS = rps
	}
	if raw := strings.TrimSpace(getenv(EnvRateLimitBurst)); raw != "" {
		burst, err := strconv.Atoi(raw)
		if err != nil || burst < 1 {
			return Config{}, fmt.Errorf("%s must be a positive integer, got %q", EnvRateLimitBurst, raw)
		}
		cfg.RateLimitBurst = burst
	} else if cfg.RateLimitRPS > 0 {
		cfg.RateLimitBurst = int(math.Ceil(cfg.RateLimitRPS))
	}
	return cfg, nil
}

func parseBoolEnv(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be 1/true/yes/on or 0/false/no/off, got %q", name, raw)
	}
}
