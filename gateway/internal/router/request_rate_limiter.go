package router

import (
	"math"
	"sync"
	"time"
)

const (
	requestRateMaxBuckets    = 4096
	requestRateBucketTTL     = 5 * time.Minute
	requestRatePruneInterval = time.Minute
)

type requestRateDecision struct {
	Admitted          bool
	Limit             int
	Remaining         int
	RetryAfterSeconds int
}

type requestRateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*requestRateBucket
	lastPruned time.Time
}

type requestRateBucket struct {
	tokens   float64
	last     time.Time
	lastSeen time.Time
	ttl      time.Duration
}

func newRequestRateLimiter() *requestRateLimiter {
	return &requestRateLimiter{buckets: make(map[string]*requestRateBucket)}
}

func (l *requestRateLimiter) allow(key string, limit int, now time.Time) requestRateDecision {
	return l.allowWithRefillPeriod(key, limit, now, time.Second)
}

func (l *requestRateLimiter) allowPerMinute(key string, limit int, now time.Time) requestRateDecision {
	return l.allowWithRefillPeriod(key, limit, now, time.Minute)
}

func (l *requestRateLimiter) peekWithRefillPeriod(key string, limit int, now time.Time, period time.Duration) bool {
	if limit <= 0 || key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	bucket := l.buckets[key]
	if bucket == nil {
		return true
	}
	capacity := float64(limit)
	tokens := bucket.tokens
	elapsed := math.Max(0, now.Sub(bucket.last).Seconds())
	if elapsed > 0 {
		tokens = math.Min(capacity, tokens+elapsed*capacity/period.Seconds())
	}
	return tokens >= 1
}

func (l *requestRateLimiter) allowWithRefillPeriod(key string, limit int, now time.Time, period time.Duration) requestRateDecision {
	if limit <= 0 || key == "" {
		return requestRateDecision{Admitted: true, Limit: limit}
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	capacity := float64(limit)
	ttl := max(period, requestRateBucketTTL)
	bucket := l.buckets[key]
	if bucket == nil {
		l.pruneForInsertLocked(now)
		bucket = &requestRateBucket{tokens: capacity, last: now, ttl: ttl}
		l.buckets[key] = bucket
	} else if ttl > bucket.ttl {
		bucket.ttl = ttl
	}
	tokens := bucket.tokens
	elapsed := math.Max(0, now.Sub(bucket.last).Seconds())
	if elapsed > 0 {
		tokens = math.Min(capacity, tokens+elapsed*capacity/period.Seconds())
	}
	bucket.lastSeen = now

	if tokens >= 1 {
		// Commit refill only on consumption so denied probes cannot accumulate rounding error.
		bucket.tokens = tokens - 1
		if now.After(bucket.last) {
			bucket.last = now
		}
		return requestRateDecision{
			Admitted:  true,
			Limit:     limit,
			Remaining: int(math.Floor(bucket.tokens)),
		}
	}

	retryAfter := int(math.Ceil((1-bucket.tokens)*period.Seconds()/capacity - elapsed))
	if retryAfter < 1 {
		retryAfter = 1
	}
	return requestRateDecision{
		Admitted:          false,
		Limit:             limit,
		Remaining:         0,
		RetryAfterSeconds: retryAfter,
	}
}

func (l *requestRateLimiter) pruneForInsertLocked(now time.Time) {
	if len(l.buckets) < requestRateMaxBuckets {
		if !l.lastPruned.IsZero() && now.Sub(l.lastPruned) < requestRatePruneInterval {
			return
		}
		l.pruneExpiredLocked(now)
		return
	}
	l.pruneExpiredLocked(now)
	for len(l.buckets) >= requestRateMaxBuckets {
		l.evictOldestLocked()
	}
}

func (l *requestRateLimiter) pruneExpiredLocked(now time.Time) {
	if !l.lastPruned.IsZero() && now.Sub(l.lastPruned) < requestRatePruneInterval && len(l.buckets) < requestRateMaxBuckets {
		return
	}
	l.lastPruned = now
	for key, bucket := range l.buckets {
		ttl := bucket.ttl
		if ttl <= 0 {
			ttl = requestRateBucketTTL
		}
		if bucket.lastSeen.Before(now.Add(-ttl)) {
			delete(l.buckets, key)
		}
	}
}

func (l *requestRateLimiter) evictOldestLocked() {
	var oldestKey string
	var oldestSeen time.Time
	for key, bucket := range l.buckets {
		if oldestKey == "" || bucket.lastSeen.Before(oldestSeen) {
			oldestKey = key
			oldestSeen = bucket.lastSeen
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}
