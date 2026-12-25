package agent

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

const (
	// DefaultStreamMaxRetries is the default maximum number of retries per model
	// step after a transient streaming or transport error.
	DefaultStreamMaxRetries = 3
	// DefaultStreamRetryBaseDelay is the initial backoff delay before retry #1.
	DefaultStreamRetryBaseDelay = 500 * time.Millisecond
	// DefaultStreamRetryMaxDelay caps exponential backoff and provider Retry-After.
	DefaultStreamRetryMaxDelay = 8 * time.Second
	// DefaultStreamRetryJitter applies symmetric ±25% jitter to exponential backoff
	// delays to avoid synchronized retry storms against upstream gateways.
	DefaultStreamRetryJitter = 0.25
)

// StreamRetryPolicy configures bounded jittered exponential backoff retries for
// transient model streaming and transport failures.
//
// Zero-value fields use sensible defaults (DefaultStreamMaxRetries,
// DefaultStreamRetryBaseDelay, DefaultStreamRetryMaxDelay, DefaultStreamRetryJitter).
// Set Disable=true to disable retries completely.
type StreamRetryPolicy struct {
	// Disable disables automatic stream retries (zero retries).
	Disable bool
	// MaxRetries bounds retry attempts per step (0 uses DefaultStreamMaxRetries
	// unless Disable is true).
	MaxRetries int
	// BaseDelay is the initial delay before retry #1 (0 uses DefaultStreamRetryBaseDelay).
	BaseDelay time.Duration
	// MaxDelay caps computed backoff and provider Retry-After (0 uses DefaultStreamRetryMaxDelay).
	MaxDelay time.Duration
	// Jitter optionally sets symmetric backoff jitter ratio in [0, 1]
	// (0 uses DefaultStreamRetryJitter).
	Jitter float64
	// RandFloat optionally supplies a uniform [0, 1) random float for
	// deterministic jitter tests. Returning 0.5 yields the unjittered base delay.
	RandFloat func() float64
	// Sleep optionally overrides backoff waiting for deterministic unit tests.
	// When nil, a context-aware timer sleep is used.
	Sleep func(ctx context.Context, d time.Duration) error
}

func (p StreamRetryPolicy) validate() error {
	if p.MaxRetries < 0 {
		return fmt.Errorf("agent: invalid StreamRetry.MaxRetries %d", p.MaxRetries)
	}
	if p.BaseDelay < 0 {
		return fmt.Errorf("agent: invalid StreamRetry.BaseDelay %s", p.BaseDelay)
	}
	if p.MaxDelay < 0 {
		return fmt.Errorf("agent: invalid StreamRetry.MaxDelay %s", p.MaxDelay)
	}
	if p.MaxDelay > 0 && p.BaseDelay > 0 && p.MaxDelay < p.BaseDelay {
		return fmt.Errorf("agent: invalid StreamRetry.MaxDelay %s < BaseDelay %s", p.MaxDelay, p.BaseDelay)
	}
	if math.IsNaN(p.Jitter) || math.IsInf(p.Jitter, 0) || p.Jitter < 0 || p.Jitter > 1 {
		return fmt.Errorf("agent: invalid StreamRetry.Jitter %v (must be in [0, 1])", p.Jitter)
	}
	return nil
}

func (p StreamRetryPolicy) effectiveMaxRetries() int {
	if p.Disable {
		return 0
	}
	if p.MaxRetries > 0 {
		return p.MaxRetries
	}
	return DefaultStreamMaxRetries
}

func (p StreamRetryPolicy) effectiveBaseDelay() time.Duration {
	if p.BaseDelay > 0 {
		return p.BaseDelay
	}
	return DefaultStreamRetryBaseDelay
}

func (p StreamRetryPolicy) effectiveMaxDelay() time.Duration {
	if p.MaxDelay > 0 {
		return p.MaxDelay
	}
	base := p.effectiveBaseDelay()
	if DefaultStreamRetryMaxDelay < base {
		return base
	}
	return DefaultStreamRetryMaxDelay
}

func (p StreamRetryPolicy) effectiveJitter() float64 {
	if p.Jitter > 0 {
		return p.Jitter
	}
	return DefaultStreamRetryJitter
}

func (p StreamRetryPolicy) nextRandFloat() float64 {
	if p.RandFloat != nil {
		return p.RandFloat()
	}
	return rand.Float64()
}

// backoffDelay computes bounded jittered exponential backoff for 1-indexed
// retry attempt, honoring provider Retry-After as a floor (capped at effectiveMaxDelay).
func (p StreamRetryPolicy) backoffDelay(attempt int, err error) time.Duration {
	base := p.effectiveBaseDelay()
	maxD := p.effectiveMaxDelay()

	delay := base
	if delay > maxD {
		delay = maxD
	}
	for i := 1; i < attempt; i++ {
		if delay >= maxD || delay > maxD/2 {
			delay = maxD
			break
		}
		delay *= 2
	}
	if delay > maxD {
		delay = maxD
	}

	jitter := p.effectiveJitter()
	if delay > 0 && jitter > 0 {
		r := p.nextRandFloat()
		if math.IsNaN(r) || r < 0 {
			r = 0
		} else if r >= 1 {
			r = math.Nextafter(1.0, 0)
		}
		factor := 1.0 + jitter*(2*r-1.0)
		if factor != 1.0 {
			v := float64(delay) * factor
			rounded := math.Round(v)
			if rounded >= float64(maxD) || rounded >= float64(math.MaxInt64) {
				delay = maxD
			} else {
				jittered := time.Duration(rounded)
				if jittered < time.Millisecond && delay >= time.Millisecond {
					jittered = time.Millisecond
				} else if jittered <= 0 {
					jittered = 1
				}
				if jittered > maxD {
					jittered = maxD
				}
				delay = jittered
			}
		}
	}

	if ra := llm.RetryAfterOf(err); ra > 0 {
		if ra > maxD {
			ra = maxD
		}
		if ra > delay {
			delay = ra
		}
	}
	return delay
}

func (p StreamRetryPolicy) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.Sleep != nil {
		if err := p.Sleep(ctx, d); err != nil {
			return err
		}
		return ctx.Err()
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
