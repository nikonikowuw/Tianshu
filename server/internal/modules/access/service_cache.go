package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/database"
	"tianshu/internal/shared/apperr"
)

const (
	userAccessCacheTTL     = 5 * time.Minute
	cacheInvalidateTimeout = 5 * time.Second
	cacheShardCount        = 64
	maxShardGenEntries     = 256
	cacheDeleteChunkSize   = 500
)

type userCacheToken struct {
	epoch uint64
	gen   uint64
}

type userCacheShard struct {
	mu    sync.Mutex
	epoch uint64
	gens  map[uuid.UUID]uint64
}

// GetUserAccess returns the current roles and permissions for userID using read-through caching.
func (s *Service) GetUserAccess(ctx context.Context, userID uuid.UUID) (UserAccess, error) {
	key := userCacheKey(userID)
	inTx := database.InTx(ctx)
	if s.cache != nil && !inTx {
		raw, err := s.cache.Get(ctx, key)
		if err == nil {
			var cached UserAccess
			if unmarshalErr := json.Unmarshal(raw, &cached); unmarshalErr == nil {
				return ensureNonNilSlices(cached), nil
			}
		} else if !errors.Is(err, cache.ErrNotFound) {
			s.log.Warn("access cache get failed, falling back to database", "user_id", userID, "error", err)
		}
	}

	tokBefore := s.readCacheToken(userID)

	ua, err := s.store.GetUserAccessData(ctx, userID)
	if err != nil {
		return UserAccess{}, apperr.Internal(fmt.Errorf("load user access %s: %w", userID, err))
	}
	result := ensureNonNilSlices(ua)

	if s.cache != nil && !inTx {
		if encoded, marshalErr := json.Marshal(result); marshalErr == nil {
			s.writeCacheIfUnchanged(ctx, userID, key, tokBefore, encoded)
		}
	}
	return result, nil
}

// HasPermission reports whether userID currently holds permissionCode.
func (s *Service) HasPermission(ctx context.Context, userID uuid.UUID, permissionCode string) (bool, error) {
	ua, err := s.GetUserAccess(ctx, userID)
	if err != nil {
		return false, err
	}
	return slices.Contains(ua.Permissions, permissionCode), nil
}

// scheduleCacheInvalidate defers permission cache eviction until after the enclosing transaction commits,
// bounding cache operations with a short timeout so remote backends cannot stall HTTP responses.
func (s *Service) scheduleCacheInvalidate(txCtx context.Context, userIDs ...uuid.UUID) {
	if len(userIDs) == 0 {
		return
	}
	idsCopy := slices.Clone(userIDs)
	database.AfterCommit(txCtx, func() {
		invCtx, cancel := context.WithTimeout(context.WithoutCancel(txCtx), cacheInvalidateTimeout)
		defer cancel()
		s.InvalidateUserCache(invCtx, idsCopy...)
	})
}

// InvalidateUserCache removes cached roles and permissions for the provided user IDs.
func (s *Service) InvalidateUserCache(ctx context.Context, userIDs ...uuid.UUID) {
	if s.cache == nil || len(userIDs) == 0 {
		return
	}
	var byShard [cacheShardCount][]uuid.UUID
	seen := make(map[uuid.UUID]struct{}, len(userIDs))
	for _, id := range userIDs {
		if id == uuid.Nil {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		idx := cacheShardIndex(id)
		byShard[idx] = append(byShard[idx], id)
	}
	if len(seen) == 0 {
		return
	}

	for idx := range byShard {
		ids := byShard[idx]
		if len(ids) == 0 {
			continue
		}
		keys := make([]string, 0, len(ids))
		for _, id := range ids {
			keys = append(keys, userCacheKey(id))
		}

		sh := &s.cacheShards[idx]
		sh.mu.Lock()
		if sh.gens == nil {
			sh.gens = make(map[uuid.UUID]uint64, len(ids))
		}
		for _, id := range ids {
			sh.gens[id]++
		}
		if len(sh.gens) > maxShardGenEntries {
			// Rotate the shard epoch and clear per-user counters so cache generation state stays bounded.
			sh.epoch++
			clear(sh.gens)
		}
		for start := 0; start < len(keys); start += cacheDeleteChunkSize {
			end := min(start+cacheDeleteChunkSize, len(keys))
			if err := s.cache.Delete(ctx, keys[start:end]...); err != nil {
				s.log.Warn("access cache invalidate failed", "count", end-start, "error", err)
			}
		}
		sh.mu.Unlock()
	}
}

func (s *Service) readCacheToken(userID uuid.UUID) userCacheToken {
	sh := &s.cacheShards[cacheShardIndex(userID)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return userCacheToken{
		epoch: sh.epoch,
		gen:   sh.gens[userID],
	}
}

func (s *Service) writeCacheIfUnchanged(ctx context.Context, userID uuid.UUID, key string, expected userCacheToken, encoded []byte) {
	sh := &s.cacheShards[cacheShardIndex(userID)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.epoch != expected.epoch || sh.gens[userID] != expected.gen {
		return
	}
	if setErr := s.cache.Set(ctx, key, encoded, userAccessCacheTTL); setErr != nil {
		s.log.Warn("access cache set failed", "user_id", userID, "error", setErr)
	}
}

func cacheShardIndex(userID uuid.UUID) int {
	return int(userID[15]) & (cacheShardCount - 1)
}

func userCacheKey(userID uuid.UUID) string {
	return "access:user:" + userID.String()
}

func ensureNonNilSlices(ua UserAccess) UserAccess {
	if ua.Roles == nil {
		ua.Roles = make([]string, 0)
	}
	if ua.Permissions == nil {
		ua.Permissions = make([]string, 0)
	}
	return ua
}
