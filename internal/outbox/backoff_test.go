package outbox

import (
	"testing"
	"time"
)

func TestBackoffDoublesToCap(t *testing.T) {
	b := Backoff{Base: time.Second, Max: 30 * time.Second} // no jitter: exact
	want := []time.Duration{
		1 * time.Second, 2 * time.Second, 4 * time.Second,
		8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	for i, w := range want {
		if got := b.Delay(i + 1); got != w {
			t.Errorf("Delay(%d) = %s, want %s", i+1, got, w)
		}
	}
	// Absurd attempt counts must cap, not overflow into negatives.
	if got := b.Delay(1000); got != 30*time.Second {
		t.Errorf("Delay(1000) = %s, want cap", got)
	}
	if got := b.Delay(0); got != time.Second {
		t.Errorf("Delay(0) = %s, want base (attempt clamped to 1)", got)
	}
}

func TestBackoffJitterBounds(t *testing.T) {
	for _, r := range []float64{0, 0.5, 0.999} {
		b := Backoff{Base: 10 * time.Second, Max: time.Minute, Jitter: 0.2,
			Rand: func() float64 { return r }}
		got := b.Delay(1)
		if got < 8*time.Second || got > 12*time.Second {
			t.Errorf("rand=%v: Delay = %s, want within ±20%% of 10s", r, got)
		}
	}
	// Midpoint jitter is a no-op.
	b := Backoff{Base: 10 * time.Second, Max: time.Minute, Jitter: 0.2,
		Rand: func() float64 { return 0.5 }}
	if got := b.Delay(1); got != 10*time.Second {
		t.Errorf("midpoint jitter Delay = %s, want 10s", got)
	}
}

func TestBackoffZeroValueDefaults(t *testing.T) {
	var b Backoff
	if got := b.Delay(1); got != time.Second {
		t.Errorf("zero Backoff Delay(1) = %s, want 1s default", got)
	}
	d := DefaultBackoff()
	if d.Base != time.Second || d.Max != 5*time.Minute || d.Jitter != 0.2 {
		t.Errorf("DefaultBackoff = %+v", d)
	}
}
