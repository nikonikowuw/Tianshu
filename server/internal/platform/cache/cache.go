package cache

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Supported cache drivers.
const (
	DriverMemory = "memory"
	DriverRedis  = "redis"
)

// ErrNotFound is returned when a cache key does not exist or has expired.
var ErrNotFound = errors.New("cache key not found")

// Counter is the value and remaining lifetime of an integer counter key.
// TTL is zero when the key is missing and negative when the key never expires.
type Counter struct {
	Value int64
	TTL   time.Duration
}

// Cache is the unified cross-request state store. The in-process Memory driver keeps a single
// instance dependency-free; the Redis driver shares the same state across instances so rate limits,
// login cooldowns, and permission caches stay consistent when the service is horizontally scaled.
//
// All operations are atomic per call on every driver. Callers must not rely on in-process locks for
// cross-request coordination; use the counter and versioned operations instead so semantics survive
// a driver switch. Redis Cluster is not supported (multi-key scripts assume a single node).
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, keys ...string) error
	// Incr atomically increments the integer counter at key and returns its new value and remaining TTL.
	// ttl (> 0) is applied only when the increment creates the key, giving fixed-window semantics;
	// a counter left without expiration is re-armed with ttl.
	Incr(ctx context.Context, key string, ttl time.Duration) (Counter, error)
	// IncrSliding is Incr with a sliding window: every increment resets the TTL to ttl, so the counter
	// lives as long as increments keep arriving within ttl of each other.
	IncrSliding(ctx context.Context, key string, ttl time.Duration) (Counter, error)
	// IncrMany applies Incr (fixed window) to every key as a batched operation (one round trip per chunk).
	IncrMany(ctx context.Context, keys []string, ttl time.Duration) error
	// Counter returns the current counter at key; a missing key yields the zero Counter.
	Counter(ctx context.Context, key string) (Counter, error)
	// SetIfCounter stores value under key, stamped with the guard version, only if the counter at
	// guardKey still equals expected (missing counts as 0). Comparison and write are atomic.
	// Keys written this way must be read with GetIfCounter.
	SetIfCounter(ctx context.Context, guardKey string, expected int64, key string, value []byte, ttl time.Duration) (bool, error)
	// GetIfCounter returns the value written by SetIfCounter only while the counter at guardKey still
	// equals the version stamped at write time; otherwise (or when missing) it returns ErrNotFound.
	// Bumping the guard therefore invalidates the value even if deleting the key fails.
	GetIfCounter(ctx context.Context, guardKey, key string) ([]byte, error)
	Close() error
}

const (
	defaultMemoryMaxEntries = 65536
	memorySweepInterval     = time.Minute
)

type memoryEntry struct {
	data      []byte
	expiresAt time.Time
	elem      *list.Element
}

// Memory implements Cache using a bounded in-process map guarded by a mutex.
// It is the default driver for single-instance deployments that do not run Redis.
type Memory struct {
	mu         sync.RWMutex
	entries    map[string]memoryEntry
	order      *list.List
	maxEntries int
	lastSweep  time.Time
	now        func() time.Time
}

var _ Cache = (*Memory)(nil)

// MemoryOption customizes a Memory cache.
type MemoryOption func(*Memory)

// WithMaxEntries bounds the number of live entries; the least recently written entry is evicted first.
func WithMaxEntries(n int) MemoryOption {
	return func(m *Memory) {
		if n > 0 {
			m.maxEntries = n
		}
	}
}

// WithClock overrides the time source (tests only).
func WithClock(now func() time.Time) MemoryOption {
	return func(m *Memory) {
		if now != nil {
			m.now = now
		}
	}
}

// NewMemory creates a new bounded in-process memory cache.
func NewMemory(opts ...MemoryOption) *Memory {
	m := &Memory{
		entries:    make(map[string]memoryEntry),
		order:      list.New(),
		maxEntries: defaultMemoryMaxEntries,
		now:        time.Now,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Get retrieves a cloned copy of the cached value for key.
func (m *Memory) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.RLock()
	entry, ok := m.entries[key]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	if entry.expired(m.now()) {
		m.mu.Lock()
		if cur, exists := m.entries[key]; exists && cur.expired(m.now()) {
			m.removeEntryLocked(key, cur)
		}
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	return slices.Clone(entry.data), nil
}

// Set stores a cloned copy of value under key with optional TTL (<= 0 means no expiration).
func (m *Memory) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setLocked(key, slices.Clone(value), ttl, m.now())
	return nil
}

// Delete removes one or more keys from the cache.
func (m *Memory) Delete(_ context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	m.mu.Lock()
	for _, k := range keys {
		if entry, ok := m.entries[k]; ok {
			m.removeEntryLocked(k, entry)
		}
	}
	m.mu.Unlock()
	return nil
}

// Incr atomically increments the counter at key (fixed window: ttl applies on creation only).
func (m *Memory) Incr(_ context.Context, key string, ttl time.Duration) (Counter, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.incrLocked(key, ttl, false, now); err != nil {
		return Counter{}, err
	}
	return m.counterLocked(key, now)
}

// IncrSliding atomically increments the counter at key and resets its TTL on every increment.
func (m *Memory) IncrSliding(_ context.Context, key string, ttl time.Duration) (Counter, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.incrLocked(key, ttl, true, now); err != nil {
		return Counter{}, err
	}
	return m.counterLocked(key, now)
}

// IncrMany applies fixed-window Incr to every key under one lock.
func (m *Memory) IncrMany(_ context.Context, keys []string, ttl time.Duration) error {
	if len(keys) == 0 {
		return nil
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	var errs []error
	for _, key := range keys {
		if err := m.incrLocked(key, ttl, false, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Memory) incrLocked(key string, ttl time.Duration, sliding bool, now time.Time) error {
	entry, ok := m.liveEntryLocked(key, now)
	if !ok {
		m.setLocked(key, []byte("1"), ttl, now)
		return nil
	}
	cur, err := parseCounter(entry.data)
	if err != nil {
		return fmt.Errorf("incr %q: %w", key, err)
	}
	entry.data = strconv.AppendInt(nil, cur+1, 10)
	if ttl > 0 && (sliding || entry.expiresAt.IsZero()) {
		entry.expiresAt = now.Add(ttl)
	}
	m.order.MoveToBack(entry.elem)
	m.entries[key] = entry
	return nil
}

// Counter returns the counter value and remaining TTL at key.
func (m *Memory) Counter(_ context.Context, key string) (Counter, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counterLocked(key, now)
}

// SetIfCounter stores value under key only when the counter at guardKey equals expected.
func (m *Memory) SetIfCounter(
	_ context.Context,
	guardKey string,
	expected int64,
	key string,
	value []byte,
	ttl time.Duration,
) (bool, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, err := m.counterLocked(guardKey, now)
	if err != nil {
		return false, err
	}
	if cur.Value != expected {
		return false, nil
	}
	m.setLocked(key, encodeVersioned(expected, value), ttl, now)
	return true, nil
}

// GetIfCounter returns the versioned value at key while its stamped version matches guardKey.
func (m *Memory) GetIfCounter(_ context.Context, guardKey, key string) ([]byte, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.liveEntryLocked(key, now)
	if !ok {
		return nil, ErrNotFound
	}
	cur, err := m.counterLocked(guardKey, now)
	if err != nil {
		return nil, err
	}
	version, payload, err := decodeVersioned(entry.data)
	if err != nil {
		return nil, fmt.Errorf("get %q: %w", key, err)
	}
	if version != cur.Value {
		return nil, ErrNotFound
	}
	return slices.Clone(payload), nil
}

// Close clears stored entries.
func (m *Memory) Close() error {
	m.mu.Lock()
	clear(m.entries)
	m.order.Init()
	m.mu.Unlock()
	return nil
}

// expired treats the deadline itself as expired, matching Redis key expiry semantics.
func (e memoryEntry) expired(now time.Time) bool {
	return !e.expiresAt.IsZero() && !now.Before(e.expiresAt)
}

func (m *Memory) liveEntryLocked(key string, now time.Time) (memoryEntry, bool) {
	entry, ok := m.entries[key]
	if !ok {
		return memoryEntry{}, false
	}
	if entry.expired(now) {
		m.removeEntryLocked(key, entry)
		return memoryEntry{}, false
	}
	return entry, true
}

func (m *Memory) counterLocked(key string, now time.Time) (Counter, error) {
	entry, ok := m.liveEntryLocked(key, now)
	if !ok {
		return Counter{}, nil
	}
	v, err := parseCounter(entry.data)
	if err != nil {
		return Counter{}, fmt.Errorf("counter %q: %w", key, err)
	}
	ttl := time.Duration(-1)
	if !entry.expiresAt.IsZero() {
		ttl = entry.expiresAt.Sub(now)
	}
	return Counter{Value: v, TTL: ttl}, nil
}

func (m *Memory) setLocked(key string, data []byte, ttl time.Duration, now time.Time) {
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = now.Add(ttl)
	}

	if existing, ok := m.entries[key]; ok {
		m.order.MoveToBack(existing.elem)
		existing.data = data
		existing.expiresAt = expiresAt
		m.entries[key] = existing
		return
	}

	maxCap := m.maxEntries
	if maxCap <= 0 {
		maxCap = defaultMemoryMaxEntries
	}
	if len(m.entries) >= maxCap {
		if m.lastSweep.IsZero() || !now.Before(m.lastSweep.Add(memorySweepInterval)) {
			for k, entry := range m.entries {
				if entry.expired(now) {
					m.removeEntryLocked(k, entry)
				}
			}
			m.lastSweep = now
		}
		for len(m.entries) >= maxCap {
			oldest := m.order.Front()
			if oldest == nil {
				break
			}
			oldestKey, _ := oldest.Value.(string)
			if entry, ok := m.entries[oldestKey]; ok {
				m.removeEntryLocked(oldestKey, entry)
			} else {
				m.order.Remove(oldest)
			}
		}
	}

	elem := m.order.PushBack(key)
	m.entries[key] = memoryEntry{
		data:      data,
		expiresAt: expiresAt,
		elem:      elem,
	}
}

func (m *Memory) removeEntryLocked(key string, entry memoryEntry) {
	delete(m.entries, key)
	if entry.elem != nil {
		m.order.Remove(entry.elem)
	}
}

func parseCounter(data []byte) (int64, error) {
	v, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil {
		return 0, errors.New("value is not an integer counter")
	}
	return v, nil
}

// Versioned values are stored as "<decimal version>|<payload>" by every driver.
const versionSeparator = '|'

func encodeVersioned(version int64, payload []byte) []byte {
	out := strconv.AppendInt(make([]byte, 0, len(payload)+21), version, 10)
	out = append(out, versionSeparator)
	return append(out, payload...)
}

func decodeVersioned(data []byte) (int64, []byte, error) {
	idx := bytes.IndexByte(data, versionSeparator)
	if idx <= 0 {
		return 0, nil, errors.New("value is not a versioned entry")
	}
	version, err := parseCounter(data[:idx])
	if err != nil {
		return 0, nil, errors.New("value is not a versioned entry")
	}
	return version, data[idx+1:], nil
}
