package github

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWriteThrottler_BurstRefillAndRetryAfter(t *testing.T) {
	t.Parallel()

	clk := &mutableClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	var slept time.Duration
	throttler := NewWriteThrottler(ThrottlerConfig{
		RatePerSecond: 1.0,
		Burst:         2,
		Clock:         clk,
		Sleep: func(_ context.Context, d time.Duration) error {
			slept += d
			clk.Advance(d)
			return nil
		},
	})

	ctx := context.Background()
	// First 2 calls consume the burst without sleeping.
	if err := throttler.Wait(ctx, 100); err != nil {
		t.Fatalf("Wait 1: %v", err)
	}
	if err := throttler.Wait(ctx, 100); err != nil {
		t.Fatalf("Wait 2: %v", err)
	}
	if slept != 0 {
		t.Fatalf("expected 0 sleep within burst, got %v", slept)
	}

	// 3rd call must sleep ~1s.
	if err := throttler.Wait(ctx, 100); err != nil {
		t.Fatalf("Wait 3: %v", err)
	}
	if slept < 900*time.Millisecond {
		t.Fatalf("expected ~1s sleep after burst exhaustion, got %v", slept)
	}

	// Installation 200 has its own independent bucket.
	sleptBefore := slept
	if err := throttler.Wait(ctx, 200); err != nil {
		t.Fatalf("Wait install 200: %v", err)
	}
	if slept != sleptBefore {
		t.Fatalf("expected install 200 to not sleep, slept delta=%v", slept-sleptBefore)
	}

	// Retry-After blocks installation 200 even with remaining burst.
	throttler.RecordRetryAfter(200, 5*time.Second)
	if err := throttler.Wait(ctx, 200); err != nil {
		t.Fatalf("Wait install 200 after Retry-After: %v", err)
	}
	if slept-sleptBefore != 5*time.Second {
		t.Fatalf("expected 5s Retry-After sleep, got %v", slept-sleptBefore)
	}
}

func TestWriteThrottler_ContextCancellation(t *testing.T) {
	t.Parallel()

	throttler := NewWriteThrottler(ThrottlerConfig{
		RatePerSecond: 0.1,
		Burst:         1,
	})
	if err := throttler.Wait(context.Background(), 1); err != nil {
		t.Fatalf("initial Wait: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := throttler.Wait(ctx, 1)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	if d, ok := ParseRetryAfter("15", now); !ok || d != 15*time.Second {
		t.Fatalf("expected 15s, got %v (ok=%v)", d, ok)
	}

	futureDate := now.Add(30 * time.Second).Format("Mon, 02 Jan 2006 15:04:05 GMT")
	if d, ok := ParseRetryAfter(futureDate, now); !ok || d != 30*time.Second {
		t.Fatalf("expected 30s from HTTP-date, got %v (ok=%v)", d, ok)
	}

	if _, ok := ParseRetryAfter("0", now); ok {
		t.Fatal("expected false for 0")
	}
	if _, ok := ParseRetryAfter("invalid", now); ok {
		t.Fatal("expected false for invalid header")
	}
}
