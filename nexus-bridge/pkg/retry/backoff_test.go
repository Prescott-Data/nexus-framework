package retry

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

func TestNextFirstDelayIsMin(t *testing.T) {
	t.Parallel()
	b := New(Policy{Min: 10 * time.Millisecond, Max: time.Second})
	if got := b.Next(); got != 10*time.Millisecond {
		t.Fatalf("Next() = %v, want %v", got, 10*time.Millisecond)
	}
}

func TestNextDoublesUntilMax(t *testing.T) {
	t.Parallel()
	b := New(Policy{Min: 10 * time.Millisecond, Max: 100 * time.Millisecond})
	want := []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		40 * time.Millisecond,
		80 * time.Millisecond,
		100 * time.Millisecond,
		100 * time.Millisecond,
	}
	for i, w := range want {
		if got := b.Next(); got != w {
			t.Fatalf("Next() call %d = %v, want %v", i+1, got, w)
		}
	}
}

func TestNextNeverExceedsMax(t *testing.T) {
	t.Parallel()
	b := New(Policy{Min: 100 * time.Millisecond, Max: 100 * time.Millisecond, Jitter: 50 * time.Millisecond})
	for i := 0; i < 1000; i++ {
		got := b.Next()
		if got > 100*time.Millisecond {
			t.Fatalf("Next() call %d = %v, exceeds Max %v", i+1, got, 100*time.Millisecond)
		}
	}
}

func TestNextJitterStaysWithinBounds(t *testing.T) {
	t.Parallel()
	const min, max = 10 * time.Millisecond, 20 * time.Millisecond
	b := New(Policy{Min: min, Max: max, Jitter: 5 * time.Millisecond})
	for i := 0; i < 500; i++ {
		got := b.Next()
		if got < min || got > max {
			t.Fatalf("Next() call %d = %v, outside [%v, %v]", i+1, got, min, max)
		}
	}
}

func TestNextNonPositiveJitterIsDisabled(t *testing.T) {
	t.Parallel()
	for _, jitter := range []time.Duration{0, -1 * time.Millisecond} {
		b := New(Policy{Min: 10 * time.Millisecond, Max: time.Second, Jitter: jitter})
		if got := b.Next(); got != 10*time.Millisecond {
			t.Fatalf("Jitter=%v: Next() = %v, want %v", jitter, got, 10*time.Millisecond)
		}
	}
}

func TestNextOverflowSaturatesAtMax(t *testing.T) {
	t.Parallel()
	b := New(Policy{Min: math.MaxInt64/2 + 1, Max: math.MaxInt64})
	first := b.Next()
	if first <= 0 {
		t.Fatalf("first Next() = %v, want positive", first)
	}
	if got := b.Next(); got != math.MaxInt64 {
		t.Fatalf("second Next() = %v, want %v", got, time.Duration(math.MaxInt64))
	}
}

func TestNewNonPositiveMinClampsToZero(t *testing.T) {
	t.Parallel()
	b := New(Policy{Min: -5 * time.Millisecond, Max: 10 * time.Millisecond})
	if got := b.Next(); got != 0 {
		t.Fatalf("Next() = %v, want 0", got)
	}
}

func TestWaitReturnsContextCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := New(Policy{}).Wait(ctx, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait() error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Wait() took %v after cancellation, want immediate return", elapsed)
	}
}

func TestWaitReturnsNilAfterDelay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if err := New(Policy{}).Wait(ctx, time.Millisecond); err != nil {
		t.Fatalf("Wait() error = %v, want nil", err)
	}
}

func TestWaitDoesNotSleepForZero(t *testing.T) {
	t.Parallel()
	if err := New(Policy{}).Wait(context.Background(), 0); err != nil {
		t.Fatalf("Wait() error = %v, want nil", err)
	}
}
