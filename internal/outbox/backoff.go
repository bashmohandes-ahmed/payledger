package outbox

import (
	"math/rand/v2"
	"time"
)

// Backoff is exponential retry delay with symmetric jitter:
//
//	delay(attempt) = min(Max, Base * 2^(attempt-1)) * (1 ± Jitter)
//
// Jitter matters when a downstream outage fails a whole batch at
// once: without it every event retries in lockstep and hammers the
// recovering consumer. Rand is injectable so tests are exact; the
// zero value is usable and gets production defaults from Delay's
// caller via DefaultBackoff.
type Backoff struct {
	Base   time.Duration
	Max    time.Duration
	Jitter float64 // 0..1 fraction, e.g. 0.2 means ±20%
	Rand   func() float64
}

// DefaultBackoff: 1s, 2s, 4s, … capped at 5 minutes, ±20% jitter.
// With the relay's default 8 attempts an event gets roughly four
// minutes of retries before dead-lettering — long enough for a
// deploy or a brief outage, short enough that a poison event surfaces
// to operators the same hour.
func DefaultBackoff() Backoff {
	return Backoff{Base: time.Second, Max: 5 * time.Minute, Jitter: 0.2}
}

// Delay returns how long to wait before the next delivery after
// `attempt` failed attempts (attempt >= 1).
func (b Backoff) Delay(attempt int) time.Duration {
	base, max := b.Base, b.Max
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	if attempt < 1 {
		attempt = 1
	}
	// Double per attempt, stopping at the cap; the loop bound keeps
	// the shift from overflowing no matter how large attempt gets.
	delay := base
	for i := 1; i < attempt && delay < max; i++ {
		delay *= 2
		if delay > max || delay < 0 {
			delay = max
		}
	}
	if delay > max {
		delay = max
	}
	if b.Jitter > 0 {
		r := b.Rand
		if r == nil {
			r = rand.Float64
		}
		jitter := b.Jitter
		if jitter > 1 {
			jitter = 1
		}
		// factor in [1-jitter, 1+jitter)
		factor := 1 - jitter + 2*jitter*r()
		delay = time.Duration(float64(delay) * factor)
		if delay < 0 {
			delay = 0
		}
	}
	return delay
}
