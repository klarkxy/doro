package agent

import (
	"context"
	"fmt"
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
)

// StreamRetryPolicy configures bounded exponential backoff retries for
// transient model streaming and transport failures.
//
// Zero-value fields use sensible defaults (DefaultStreamMaxRetries,
// DefaultStreamRetryBaseDelay, DefaultStreamRetryMaxDelay). Set Disable=true
// to disable retries completely.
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

// backoffDelay computes bounded exponential backoff for 1-indexed retry attempt,
// honoring provider Retry-After when larger (still capped at effectiveMaxDelay).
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
	if ra := llm.RetryAfterOf(err); ra > delay {
		if ra > maxD {
			delay = maxD
		} else {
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
