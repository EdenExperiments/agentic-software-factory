package github

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
)

const (
	defaultWriteRatePerSec = 2.0
	defaultWriteBurst      = 5
)

// ThrottlerConfig configures the per-installation write throttler.
type ThrottlerConfig struct {
	RatePerSecond float64
	Burst         int
	Clock         core.Clock
	Sleep         func(ctx context.Context, d time.Duration) error
}

// WriteThrottler enforces per-installation token-bucket rate limits and Retry-After
// backoffs for mutating GitHub REST and GraphQL requests.
type WriteThrottler struct {
	rate  float64
	burst int
	clock core.Clock
	sleep func(ctx context.Context, d time.Duration) error

	mu      sync.Mutex
	buckets map[int64]*tokenBucket
}

type tokenBucket struct {
	mu           sync.Mutex
	rate         float64
	burst        int
	tokens       float64
	lastRefill   time.Time
	blockedUntil time.Time
}

// NewWriteThrottler constructs a per-installation write throttler.
func NewWriteThrottler(cfg ThrottlerConfig) *WriteThrottler {
	rate := cfg.RatePerSecond
	if rate <= 0 {
		rate = defaultWriteRatePerSec
	}
	burst := cfg.Burst
	if burst <= 0 {
		burst = defaultWriteBurst
	}
	clock := cfg.Clock
	if clock == nil {
		clock = wallClock{}
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}

	return &WriteThrottler{
		rate:    rate,
		burst:   burst,
		clock:   clock,
		sleep:   sleepFn,
		buckets: make(map[int64]*tokenBucket),
	}
}

// Wait blocks until the installation has write capacity or ctx is cancelled.
func (t *WriteThrottler) Wait(ctx context.Context, installationID int64) error {
	b := t.bucket(installationID)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		waitDur, ok := b.tryAcquire(t.clock.Now().UTC())
		if ok {
			return nil
		}
		if err := t.sleep(ctx, waitDur); err != nil {
			return err
		}
	}
}

// RecordRetryAfter pauses writes for the given installation for at least d.
func (t *WriteThrottler) RecordRetryAfter(installationID int64, d time.Duration) {
	if d <= 0 {
		return
	}
	b := t.bucket(installationID)
	until := t.clock.Now().UTC().Add(d)

	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.blockedUntil) {
		b.blockedUntil = until
	}
}

func (t *WriteThrottler) bucket(installationID int64) *tokenBucket {
	t.mu.Lock()
	defer t.mu.Unlock()

	b, ok := t.buckets[installationID]
	if ok {
		return b
	}
	b = &tokenBucket{
		rate:       t.rate,
		burst:      t.burst,
		tokens:     float64(t.burst),
		lastRefill: t.clock.Now().UTC(),
	}
	t.buckets[installationID] = b
	return b
}

func (b *tokenBucket) tryAcquire(now time.Time) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if now.Before(b.blockedUntil) {
		return b.blockedUntil.Sub(now), false
	}

	if elapsed := now.Sub(b.lastRefill).Seconds(); elapsed > 0 {
		b.tokens = math.Min(float64(b.burst), b.tokens+elapsed*b.rate)
		b.lastRefill = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return 0, true
	}

	neededSec := (1.0 - b.tokens) / b.rate
	waitDur := time.Duration(neededSec * float64(time.Second))
	if waitDur < time.Millisecond {
		waitDur = time.Millisecond
	}
	return waitDur, false
}

// ParseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date).
func ParseRetryAfter(headerVal string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(headerVal)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		d := ts.Sub(now)
		if d <= 0 {
			return 0, false
		}
		return d, true
	}
	return 0, false
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type wallClock struct{}

func (wallClock) Now() time.Time {
	return time.Now()
}
