package auth

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/platform/cache"
)

const (
	maxLoginFailures        = 10
	loginCooldownDuration   = 15 * time.Minute
	loginFailWindowDuration = 15 * time.Minute
)

type loginFailureState struct {
	Count        int       `json:"count"`
	BlockedUntil time.Time `json:"blockedUntil"`
}

func (s *Service) failLockForKey(key string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &s.failLocks[h.Sum32()%failLockShardCount]
}

func (s *Service) checkLoginCooldownByKeys(ctx context.Context, keys []string) int {
	if s.cache == nil {
		return 0
	}
	now := s.now().UTC()
	var maxRetry int
	for _, key := range keys {
		raw, err := s.cache.Get(ctx, key)
		if err != nil {
			if !errors.Is(err, cache.ErrNotFound) {
				s.log.Warn("read login cooldown cache failed", "key", key, "error", err)
			}
			continue
		}
		var st loginFailureState
		if err := json.Unmarshal(raw, &st); err != nil {
			s.log.Warn("unmarshal login cooldown state failed", "key", key, "error", err)
			continue
		}
		if now.Before(st.BlockedUntil) {
			secs := max(int(math.Ceil(st.BlockedUntil.Sub(now).Seconds())), 1)
			if secs > maxRetry {
				maxRetry = secs
			}
		}
	}
	return maxRetry
}

func (s *Service) recordLoginFailureByKeys(ctx context.Context, keys []string) {
	if s.cache == nil {
		return
	}
	now := s.now().UTC()
	for _, key := range keys {
		mu := s.failLockForKey(key)
		mu.Lock()
		var st loginFailureState
		raw, err := s.cache.Get(ctx, key)
		if err == nil {
			if unmarshalErr := json.Unmarshal(raw, &st); unmarshalErr != nil {
				s.log.Warn("unmarshal login cooldown state failed", "key", key, "error", unmarshalErr)
				st = loginFailureState{}
			} else if !st.BlockedUntil.IsZero() && !now.Before(st.BlockedUntil) {
				st = loginFailureState{}
			}
		} else if !errors.Is(err, cache.ErrNotFound) {
			s.log.Warn("read login cooldown cache failed", "key", key, "error", err)
		}

		st.Count++
		ttl := loginFailWindowDuration
		if st.Count >= maxLoginFailures {
			st.BlockedUntil = now.Add(loginCooldownDuration)
			ttl = loginCooldownDuration
		}
		encoded, marshalErr := json.Marshal(st)
		if marshalErr != nil {
			s.log.Warn("marshal login cooldown state failed", "key", key, "error", marshalErr)
		} else if setErr := s.cache.Set(ctx, key, encoded, ttl); setErr != nil {
			s.log.Warn("write login cooldown cache failed", "key", key, "error", setErr)
		}
		mu.Unlock()
	}
}

func (s *Service) clearLoginFailuresByKeys(ctx context.Context, keys []string) {
	if s.cache == nil {
		return
	}
	for _, key := range keys {
		mu := s.failLockForKey(key)
		mu.Lock()
		if err := s.cache.Delete(ctx, key); err != nil {
			s.log.Warn("delete login cooldown cache failed", "key", key, "error", err)
		}
		mu.Unlock()
	}
}

func preLookupFailKeys(ip, identifier string) []string {
	keys := make([]string, 0, 2)
	if identifier != "" {
		keys = append(keys, "auth:fail:acct:"+identifier)
		if ip != "" {
			keys = append(keys, "auth:fail:ipacct:"+ip+":"+identifier)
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
		k1 := "auth:fail:acct:" + subject
		if _, dup := seen[k1]; !dup {
			seen[k1] = struct{}{}
			keys = append(keys, k1)
		}
		if ip != "" {
			k2 := "auth:fail:ipacct:" + ip + ":" + subject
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
