package ratelimit

import (
	"container/list"
	"math"
	"sync"
	"time"
)

const (
	defaultLimit      = 60
	defaultWindow     = time.Minute
	defaultMaxBuckets = 4096
)

// Config configures a bounded, in-process fixed-window rate limiter.
type Config struct {
	Limit      int
	Window     time.Duration
	MaxBuckets int
}

type windowBucket struct {
	key     string
	count   int
	resetAt time.Time
	elem    *list.Element
}

// FixedWindow enforces a per-key fixed-window request quota in process memory
// with bounded bucket capacity and deterministic oldest-window eviction.
// Its zero value is ready to use with default Limit, Window, and MaxBuckets.
type FixedWindow struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	maxBuckets int
	buckets    map[string]*windowBucket
	order      *list.List
	lastSweep  time.Time
}

// NewFixedWindow creates a FixedWindow limiter using cfg with safe defaults.
func NewFixedWindow(cfg Config) *FixedWindow {
	l := &FixedWindow{
		limit:      cfg.Limit,
		window:     cfg.Window,
		maxBuckets: cfg.MaxBuckets,
	}
	l.ensureInitLocked()
	return l
}

func (l *FixedWindow) ensureInitLocked() {
	if l.limit <= 0 {
		l.limit = defaultLimit
	}
	if l.window <= 0 {
		l.window = defaultWindow
	}
	if l.maxBuckets <= 0 {
		l.maxBuckets = defaultMaxBuckets
	}
	if l.buckets == nil {
		l.buckets = make(map[string]*windowBucket)
	}
	if l.order == nil {
		l.order = list.New()
	}
}

// Limit returns the effective maximum requests allowed per window.
func (l *FixedWindow) Limit() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit <= 0 {
		return defaultLimit
	}
	return l.limit
}

// Peek reports the remaining retry-after seconds if key is currently rate-limited at now,
// without consuming quota. It returns 0 when key is not currently blocked.
func (l *FixedWindow) Peek(key string, now time.Time) int {
	if l == nil || key == "" {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.buckets == nil {
		return 0
	}
	limit := l.limit
	if limit <= 0 {
		limit = defaultLimit
	}
	bucket, ok := l.buckets[key]
	if !ok || !now.Before(bucket.resetAt) || bucket.count < limit {
		return 0
	}
	return retryAfterSeconds(bucket.resetAt, now)
}

// Allow checks whether key may proceed at now and consumes one unit of quota if allowed.
// When denied, retryAfter is at least 1 second. Empty keys always bypass limiting.
func (l *FixedWindow) Allow(key string, now time.Time) (allowed bool, retryAfter int) {
	if l == nil || key == "" {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureInitLocked()

	bucket, ok := l.buckets[key]
	if ok && now.Before(bucket.resetAt) {
		if bucket.count >= l.limit {
			return false, retryAfterSeconds(bucket.resetAt, now)
		}
		bucket.count++
		return true, 0
	}

	if ok {
		// Window expired for existing key: reset in place and move to tail to keep resetAt order.
		bucket.count = 1
		bucket.resetAt = now.Add(l.window)
		l.order.MoveToBack(bucket.elem)
		return true, 0
	}

	// Evict expired entries at most once per window when hitting capacity,
	// then drop the earliest-resetting bucket in O(1) so key spraying cannot evict newer counters.
	if len(l.buckets) >= l.maxBuckets {
		if l.lastSweep.IsZero() || !now.Before(l.lastSweep.Add(l.window)) {
			for k, b := range l.buckets {
				if !now.Before(b.resetAt) {
					delete(l.buckets, k)
					l.order.Remove(b.elem)
				}
			}
			l.lastSweep = now
		}
		for len(l.buckets) >= l.maxBuckets {
			oldest := l.order.Front()
			if oldest == nil {
				break
			}
			evicted, _ := oldest.Value.(*windowBucket)
			l.order.Remove(oldest)
			if evicted != nil {
				delete(l.buckets, evicted.key)
			}
		}
	}

	bucket = &windowBucket{
		key:     key,
		count:   1,
		resetAt: now.Add(l.window),
	}
	bucket.elem = l.order.PushBack(bucket)
	l.buckets[key] = bucket
	return true, 0
}

func retryAfterSeconds(resetAt, now time.Time) int {
	return max(int(math.Ceil(resetAt.Sub(now).Seconds())), 1)
}
