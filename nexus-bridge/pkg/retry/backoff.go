// Package retry provides bounded exponential backoff with additive jitter and
// context-aware waiting for transport reconnection loops.
package retry

import (
	"context"
	"math/rand/v2"
	"time"
)

// Policy configures a Backoff.
type Policy struct {
	// Min is the delay used for the first attempt.
	Min time.Duration
	// Max is the upper bound for any delay returned by Next.
	Max time.Duration
	// Jitter is the maximum additive jitter. Values <= 0 disable jitter.
	Jitter time.Duration
}

// Backoff produces exponentially growing, jittered delays bounded by Policy.Max.
//
// A Backoff is not safe for concurrent use. Create one per reconnection loop.
type Backoff struct {
	policy  Policy
	current time.Duration
}

// New returns a Backoff positioned at the start of its growth sequence.
func New(p Policy) *Backoff {
	if p.Min < 0 {
		p.Min = 0
	}
	if p.Max <= 0 || p.Max < p.Min {
		p.Max = p.Min
	}
	return &Backoff{policy: p, current: p.Min}
}

// Next returns the delay for the next attempt and advances the growth sequence.
func (b *Backoff) Next() time.Duration {
	d := b.withJitter(b.current)
	b.current = b.grow(b.current)
	return d
}

// Wait blocks for d or until ctx is done, whichever comes first.
// It returns ctx.Err() if the context is cancelled.
func (b *Backoff) Wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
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
		return nil
	}
}

// grow doubles current, capping at Max and guarding against duration overflow.
func (b *Backoff) grow(current time.Duration) time.Duration {
	if current >= b.policy.Max {
		return b.policy.Max
	}
	next := current * 2
	if next <= 0 || next > b.policy.Max {
		return b.policy.Max
	}
	return next
}

// withJitter adds up to Policy.Jitter to d, never exceeding Policy.Max.
func (b *Backoff) withJitter(d time.Duration) time.Duration {
	if b.policy.Jitter <= 0 {
		return d
	}
	out := d + time.Duration(rand.Int64N(int64(b.policy.Jitter)))
	if out < d || out > b.policy.Max {
		return b.policy.Max
	}
	return out
}
