package account

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/platform/cache"
)

const (
	maxLoginFailures        = 10
	loginCooldownDuration   = 15 * time.Minute
	loginFailWindowDuration = 15 * time.Minute
)

// Login throttling state lives entirely in cache.Cache counters so it is shared across instances
// when the redis driver is enabled:
//   - auth:fail:<subject>    consecutive-failure counter, sliding loginFailWindowDuration window
//     (each failure re-arms the window, matching the "consecutive failures" baseline);
//   - auth:block:<subject>   cooldown marker armed for loginCooldownDuration once failures reach maxLoginFailures;
//   - auth:acct-rl:<subject> per-account request counter, fixed loginAccountRateWindow window.
const (
	loginFailKeyPrefix  = "auth:fail:"
	loginBlockKeyPrefix = "auth:block:"
	accountRateKeyPfx   = "auth:acct-rl:"
)

// peekAccountRate reports the Retry-After seconds when subject already exhausted its per-account budget.
func (s *Service) peekAccountRate(ctx context.Context, store cache.Cache, subject string) int {
	c, err := store.Counter(ctx, accountRateKeyPfx+subject)
	if err != nil {
		s.log.Warn("read login account rate counter failed", "error", err)
		return 0
	}
	if c.Value < maxLoginAccountRequestsPerMin {
		return 0
	}
	return retryAfterSeconds(c.TTL, loginAccountRateWindow)
}

// allowAccountRate consumes one per-account login attempt; store failures fail open with a warning.
func (s *Service) allowAccountRate(ctx context.Context, store cache.Cache, subject string) (bool, int) {
	c, err := store.Incr(ctx, accountRateKeyPfx+subject, loginAccountRateWindow)
	if err != nil {
		s.log.Warn("increment login account rate counter failed", "error", err)
		return true, 0
	}
	if c.Value <= maxLoginAccountRequestsPerMin {
		return true, 0
	}
	return false, retryAfterSeconds(c.TTL, loginAccountRateWindow)
}

func (s *Service) checkLoginCooldownByKeys(ctx context.Context, store cache.Cache, keys []string) int {
	var maxRetry int
	for _, key := range keys {
		c, err := store.Counter(ctx, loginBlockKey(key))
		if err != nil {
			s.log.Warn("read login cooldown failed", "key", key, "error", err)
			continue
		}
		if c.Value <= 0 {
			continue
		}
		if secs := retryAfterSeconds(c.TTL, loginCooldownDuration); secs > maxRetry {
			maxRetry = secs
		}
	}
	return maxRetry
}

// recordLoginFailureByKeys atomically counts a failure per subject and arms the cooldown marker when
// the threshold is reached. Atomic counters keep the threshold exact across concurrent instances.
func (s *Service) recordLoginFailureByKeys(ctx context.Context, store cache.Cache, keys []string) {
	for _, key := range keys {
		c, err := store.IncrSliding(ctx, key, loginFailWindowDuration)
		if err != nil {
			s.log.Warn("record login failure failed", "key", key, "error", err)
			continue
		}
		if c.Value < maxLoginFailures {
			continue
		}
		if _, err := store.Incr(ctx, loginBlockKey(key), loginCooldownDuration); err != nil {
			s.log.Warn("arm login cooldown failed", "key", key, "error", err)
			continue
		}
		// Start a fresh failure window once the cooldown expires.
		if err := store.Delete(ctx, key); err != nil {
			s.log.Warn("reset login failure counter failed", "key", key, "error", err)
		}
	}
}

func (s *Service) clearLoginFailuresByKeys(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	all := make([]string, 0, len(keys)*2)
	for _, key := range keys {
		all = append(all, key, loginBlockKey(key))
	}
	if err := s.cache.Delete(ctx, all...); err != nil {
		s.log.Warn("clear login failure state failed", "count", len(keys), "error", err)
	}
}

func loginBlockKey(failKey string) string {
	return loginBlockKeyPrefix + strings.TrimPrefix(failKey, loginFailKeyPrefix)
}

func retryAfterSeconds(ttl, fallback time.Duration) int {
	if ttl <= 0 {
		ttl = fallback
	}
	return max(int(math.Ceil(ttl.Seconds())), 1)
}

func preLookupFailKeys(ip, identifier string) []string {
	keys := make([]string, 0, 2)
	if identifier != "" {
		keys = append(keys, loginFailKeyPrefix+"acct:"+identifier)
		if ip != "" {
			keys = append(keys, loginFailKeyPrefix+"ipacct:"+ip+":"+identifier)
		}
	}
	return keys
}

func canonicalFailKeys(ip, identifier string, user User) []string {
	seen := make(map[string]struct{}, 8)
	keys := make([]string, 0, 8)
	addSubject := func(subject string) {
		if subject == "" {
			return
		}
		k1 := loginFailKeyPrefix + "acct:" + subject
		if _, dup := seen[k1]; !dup {
			seen[k1] = struct{}{}
			keys = append(keys, k1)
		}
		if ip != "" {
			k2 := loginFailKeyPrefix + "ipacct:" + ip + ":" + subject
			if _, dup := seen[k2]; !dup {
				seen[k2] = struct{}{}
				keys = append(keys, k2)
			}
		}
	}

	if user.ID != uuid.Nil {
		addSubject("uid:" + user.ID.String())
	}
	if uname := strings.ToLower(strings.TrimSpace(user.Username)); uname != "" {
		addSubject(uname)
	}
	if email := strings.ToLower(strings.TrimSpace(user.Email)); email != "" {
		addSubject(email)
	}
	if ident := strings.ToLower(strings.TrimSpace(identifier)); ident != "" {
		addSubject(ident)
	}
	return keys
}
