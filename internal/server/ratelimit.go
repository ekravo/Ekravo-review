package server

import (
	"math"
	"sync"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

// maxRateLimitKeys caps the bucket map so a flood of unique callers (or spoofed
// IPs behind a proxy) cannot grow it without bound.
const maxRateLimitKeys = 8192

// tokenBucket is a per-key token-bucket rate limiter. Each key refills at rate
// tokens per second up to burst tokens, and every allowed request spends one.
// It is safe for concurrent use.
//
// The limiter is a hardening control, not an authentication boundary: keys are
// derived from the connection's remote address and from authenticated GitHub
// logins, never from a spoofable header.
type tokenBucket struct {
	mu      sync.Mutex
	now     func() time.Time
	rate    float64 // tokens per second
	burst   float64 // bucket capacity
	max     int
	buckets map[string]*bucketState
}

type bucketState struct {
	tokens float64
	last   time.Time
}

// newTokenBucket builds a limiter that allows perMinute requests per key with a
// burst of up to burst. A non-positive perMinute disables the limiter (allow
// always returns true).
func newTokenBucket(perMinute, burst int) *tokenBucket {
	if perMinute <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = config.DefaultRateLimitBurst
	}
	return &tokenBucket{
		now:     time.Now,
		rate:    float64(perMinute) / 60,
		burst:   float64(burst),
		max:     maxRateLimitKeys,
		buckets: map[string]*bucketState{},
	}
}

// allow spends one token for key. When the bucket is empty it reports false and
// how long the caller should wait before retrying, which is what Retry-After
// carries. A nil limiter allows everything.
func (b *tokenBucket) allow(key string) (bool, time.Duration) {
	if b == nil {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	state, ok := b.buckets[key]
	if !ok {
		if len(b.buckets) >= b.max {
			b.shedLocked(now)
		}
		// A new key starts with a full bucket so the first burst is not
		// penalised for a decision it did not make.
		state = &bucketState{tokens: b.burst, last: now}
		b.buckets[key] = state
	}
	if elapsed := now.Sub(state.last).Seconds(); elapsed > 0 {
		state.tokens = math.Min(b.burst, state.tokens+elapsed*b.rate)
		state.last = now
	}
	if state.tokens >= 1 {
		state.tokens--
		return true, 0
	}
	missing := 1 - state.tokens
	wait := time.Duration(missing / b.rate * float64(time.Second))
	if wait < time.Second {
		// Retry-After has one-second resolution; never advise an immediate
		// retry that would be refused again.
		wait = time.Second
	}
	return false, wait
}

// shedLocked drops one bucket to make room for a new key. Fully refilled (idle)
// buckets are dropped first because forgetting them changes nothing; otherwise
// the least recently seen key goes.
func (b *tokenBucket) shedLocked(now time.Time) {
	var oldestKey string
	var oldest time.Time
	for key, state := range b.buckets {
		if state.tokens >= b.burst && now.Sub(state.last) >= time.Second {
			delete(b.buckets, key)
			return
		}
		if oldestKey == "" || state.last.Before(oldest) {
			oldestKey, oldest = key, state.last
		}
	}
	delete(b.buckets, oldestKey)
}

// len reports the number of tracked keys. Test seam.
func (b *tokenBucket) len() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.buckets)
}
