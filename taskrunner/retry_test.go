package taskrunner

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRetryPolicyJitteredBounds(t *testing.T) {
	const d = 8 * time.Second
	cases := []struct {
		name     string
		jitter   float64
		draw     float64
		expected time.Duration
	}{
		{"no jitter, lowest draw", 0, 0, d},
		{"no jitter, highest draw", 0, 0.999, d},
		{"half jitter, lowest draw", 0.5, 0, 4 * time.Second},
		{"half jitter, middle draw", 0.5, 0.5, 6 * time.Second},
		{"full jitter, lowest draw", 1, 0, 0},
		{"jitter below 0 counts as 0", -1, 0, d},
		{"jitter above 1 counts as 1", 2, 0.5, 4 * time.Second},
		{"NaN jitter counts as 0", math.NaN(), 0.5, d},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := RetryPolicy{Jitter: tc.jitter}
			assert.Equal(t, tc.expected, p.jittered(d, tc.draw))
		})
	}
}

// TestRetryPolicyDelayWithJitterStaysInRange pins the real draw: every delay
// is within the jittered range, and never zero for a jitter below 1.
func TestRetryPolicyDelayWithJitterStaysInRange(t *testing.T) {
	p := RetryPolicy{First: time.Second, Max: 4 * time.Second, Multiplier: 2, Jitter: 0.5}
	var outside []time.Duration
	for range 1000 {
		if d := p.delay(5); d < 2*time.Second || d > 4*time.Second {
			outside = append(outside, d)
		}
	}
	assert.Empty(t, outside)
}

// TestRetryPolicyDelayWithJitterVaries pins that tasks that failed together
// come due at different times.
func TestRetryPolicyDelayWithJitterVaries(t *testing.T) {
	p := RetryPolicy{First: time.Second, Multiplier: 2, Jitter: 0.5}
	seen := map[time.Duration]bool{}
	for range 20 {
		seen[p.delay(3)] = true
	}
	assert.Greater(t, len(seen), 1)
}

// TestRetryPolicyDelayWithoutJitterIsExact pins that a policy without Jitter
// keeps the delays it had before Jitter existed.
func TestRetryPolicyDelayWithoutJitterIsExact(t *testing.T) {
	p := RetryPolicy{First: time.Second, Max: 5 * time.Second, Multiplier: 2}
	delays := []time.Duration{p.delay(1), p.delay(2), p.delay(3), p.delay(4)}
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second}, delays)
}
