package cache

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultRedisKeyPrefix namespaces Tianshu keys so one Redis can be shared with other applications.
const DefaultRedisKeyPrefix = "tianshu:"

// incrManyChunkSize bounds the number of keys per IncrMany script call.
const incrManyChunkSize = 500

// RedisConfig configures the shared Redis driver.
type RedisConfig struct {
	Addr      string
	Username  string
	Password  string
	DB        int
	KeyPrefix string
	// TLS enables TLS (minimum 1.2) with server name taken from Addr.
	TLS bool
}

// Redis implements Cache on a shared Redis server so multiple service instances observe the same
// rate-limit counters, login cooldowns, and permission cache invalidations.
// Only a single Redis node (or a Sentinel/proxy endpoint presenting one) is supported, not Cluster.
type Redis struct {
	client *redis.Client
	prefix string
}

var _ Cache = (*Redis)(nil)

// luaToInt parses strict decimal integers so Redis rejects the same inputs as strconv.ParseInt.
const luaToInt = `
local function toint(v)
  if type(v) ~= 'string' or not string.match(v, '^%-?%d+$') then
    return nil
  end
  return tonumber(v)
end
`

// incrScript increments KEYS[1]. ARGV[1] = ttl ms, ARGV[2] = "1" for sliding windows.
// Fixed windows arm PEXPIRE only when the key was created or has no TTL; sliding windows always do.
var incrScript = redis.NewScript(`
local v = redis.call('INCR', KEYS[1])
local ttl = tonumber(ARGV[1])
if ttl > 0 and (ARGV[2] == '1' or v == 1 or redis.call('PTTL', KEYS[1]) == -1) then
  redis.call('PEXPIRE', KEYS[1], ttl)
end
return {v, redis.call('PTTL', KEYS[1])}
`)

// incrManyScript applies the fixed-window increment of incrScript to every key in KEYS.
var incrManyScript = redis.NewScript(`
local ttl = tonumber(ARGV[1])
for _, key in ipairs(KEYS) do
  local v = redis.call('INCR', key)
  if ttl > 0 and (v == 1 or redis.call('PTTL', key) == -1) then
    redis.call('PEXPIRE', key, ttl)
  end
end
return #KEYS
`)

// counterScript returns {value, pttl} for KEYS[1], or {0, -2} when missing.
var counterScript = redis.NewScript(luaToInt + `
local v = redis.call('GET', KEYS[1])
if not v then
  return {0, -2}
end
local n = toint(v)
if not n then
  return redis.error_reply('value is not an integer counter')
end
return {n, redis.call('PTTL', KEYS[1])}
`)

// setIfCounterScript writes KEYS[2] = ARGV[1] .. '|' .. ARGV[2] (PX ARGV[3] when > 0) only if the
// counter at KEYS[1] (missing = 0) equals ARGV[1].
var setIfCounterScript = redis.NewScript(luaToInt + `
local cur = toint(redis.call('GET', KEYS[1]) or '0')
if not cur then
  return redis.error_reply('guard is not an integer counter')
end
if cur ~= tonumber(ARGV[1]) then
  return 0
end
local value = ARGV[1] .. '|' .. ARGV[2]
local ttl = tonumber(ARGV[3])
if ttl > 0 then
  redis.call('SET', KEYS[2], value, 'PX', ttl)
else
  redis.call('SET', KEYS[2], value)
end
return 1
`)

// getIfCounterScript returns the payload of the versioned value at KEYS[2] only when its stamped
// version equals the counter at KEYS[1] (missing = 0); otherwise returns nil.
var getIfCounterScript = redis.NewScript(luaToInt + `
local raw = redis.call('GET', KEYS[2])
if not raw then
  return false
end
local cur = toint(redis.call('GET', KEYS[1]) or '0')
if not cur then
  return redis.error_reply('guard is not an integer counter')
end
local sep = string.find(raw, '|', 1, true)
local ver = sep and sep > 1 and toint(string.sub(raw, 1, sep - 1)) or nil
if not ver then
  return redis.error_reply('value is not a versioned entry')
end
if ver ~= cur then
  return false
end
return string.sub(raw, sep + 1)
`)

// NewRedis connects to Redis and verifies reachability so misconfiguration fails fast at startup.
func NewRedis(ctx context.Context, cfg RedisConfig) (*Redis, error) {
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		return nil, errors.New("redis cache: addr is required")
	}
	opts := &redis.Options{
		Addr:     addr,
		Username: cfg.Username,
		Password: cfg.Password,
		DB:       cfg.DB,
		// Short timeouts and a single retry bound the latency added to requests during a Redis outage,
		// where rate limiting fails open and permission checks fall back to PostgreSQL.
		DialTimeout:   2 * time.Second,
		ReadTimeout:   time.Second,
		WriteTimeout:  time.Second,
		MaxRetries:    1,
		DialerRetries: 1,
	}
	if cfg.TLS {
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	client := redis.NewClient(opts)
	r := &Redis{client: client, prefix: cfg.KeyPrefix}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := r.Ping(pingCtx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis cache: ping %s: %w", addr, err)
	}
	return r, nil
}

// Ping reports whether Redis is reachable (used by readiness checks).
func (r *Redis) Ping(ctx context.Context) error {
	return r.client.Ping(ctx).Err()
}

// Get retrieves the value stored at key.
func (r *Redis) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := r.client.Get(ctx, r.k(key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// Set stores value at key with optional TTL (<= 0 means no expiration).
func (r *Redis) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return r.client.Set(ctx, r.k(key), value, time.Duration(ttlMillis(ttl))*time.Millisecond).Err()
}

// Delete removes one or more keys.
func (r *Redis) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	return r.client.Del(ctx, r.ks(keys)...).Err()
}

// Incr atomically increments the counter at key (fixed window: ttl applies on creation only).
func (r *Redis) Incr(ctx context.Context, key string, ttl time.Duration) (Counter, error) {
	return r.incr(ctx, key, ttl, false)
}

// IncrSliding atomically increments the counter at key and resets its TTL on every increment.
func (r *Redis) IncrSliding(ctx context.Context, key string, ttl time.Duration) (Counter, error) {
	return r.incr(ctx, key, ttl, true)
}

func (r *Redis) incr(ctx context.Context, key string, ttl time.Duration, sliding bool) (Counter, error) {
	mode := "0"
	if sliding {
		mode = "1"
	}
	res, err := incrScript.Run(ctx, r.client, []string{r.k(key)}, ttlMillis(ttl), mode).Int64Slice()
	if err != nil {
		return Counter{}, err
	}
	return counterFromReply(res)
}

// IncrMany applies fixed-window Incr to every key, one script round trip per chunk.
func (r *Redis) IncrMany(ctx context.Context, keys []string, ttl time.Duration) error {
	for start := 0; start < len(keys); start += incrManyChunkSize {
		end := min(start+incrManyChunkSize, len(keys))
		if err := incrManyScript.Run(ctx, r.client, r.ks(keys[start:end]), ttlMillis(ttl)).Err(); err != nil {
			return err
		}
	}
	return nil
}

// Counter returns the counter value and remaining TTL at key.
func (r *Redis) Counter(ctx context.Context, key string) (Counter, error) {
	res, err := counterScript.Run(ctx, r.client, []string{r.k(key)}).Int64Slice()
	if err != nil {
		return Counter{}, err
	}
	return counterFromReply(res)
}

// SetIfCounter stores value under key only when the counter at guardKey equals expected.
func (r *Redis) SetIfCounter(
	ctx context.Context,
	guardKey string,
	expected int64,
	key string,
	value []byte,
	ttl time.Duration,
) (bool, error) {
	ok, err := setIfCounterScript.Run(
		ctx,
		r.client,
		[]string{r.k(guardKey), r.k(key)},
		strconv.FormatInt(expected, 10),
		value,
		ttlMillis(ttl),
	).Int64()
	if err != nil {
		return false, err
	}
	return ok == 1, nil
}

// GetIfCounter returns the versioned value at key while its stamped version matches guardKey.
func (r *Redis) GetIfCounter(ctx context.Context, guardKey, key string) ([]byte, error) {
	b, err := getIfCounterScript.Run(ctx, r.client, []string{r.k(guardKey), r.k(key)}).Text()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return []byte(b), nil
}

// Close releases the Redis connection pool.
func (r *Redis) Close() error {
	return r.client.Close()
}

func (r *Redis) k(key string) string {
	return r.prefix + key
}

func (r *Redis) ks(keys []string) []string {
	prefixed := make([]string, len(keys))
	for i, key := range keys {
		prefixed[i] = r.k(key)
	}
	return prefixed
}

// ttlMillis converts ttl to whole milliseconds, rounding sub-millisecond positive TTLs up to 1ms so
// Redis never stores a key without expiry where the memory driver would expire it.
func ttlMillis(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	return max(ttl.Milliseconds(), 1)
}

func counterFromReply(res []int64) (Counter, error) {
	if len(res) != 2 {
		return Counter{}, fmt.Errorf("redis cache: unexpected counter reply %v", res)
	}
	switch pttl := res[1]; {
	case pttl == -2:
		return Counter{}, nil
	case pttl < 0:
		return Counter{Value: res[0], TTL: -1}, nil
	default:
		return Counter{Value: res[0], TTL: time.Duration(pttl) * time.Millisecond}, nil
	}
}
