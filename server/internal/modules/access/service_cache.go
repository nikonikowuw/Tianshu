package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/database"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/query"
)

const (
	userAccessCacheTTL = 5 * time.Minute
	// userAccessVersionTTL bounds the lifetime of per-user invalidation counters; it only needs to
	// outlive one in-flight database read, so a day leaves a wide safety margin.
	userAccessVersionTTL   = 24 * time.Hour
	cacheInvalidateTimeout = 5 * time.Second
	cacheDeleteChunkSize   = 500
)

// AuthorizationService exposes effective roles and permissions without grant mutations.
type AuthorizationService struct {
	store authorizationStore
	cache *userAccessCache
}

// Both capabilities share cache versioning without roles depending on authorization reads.
type userAccessCache struct {
	backend cache.Cache
	log     *slog.Logger
}

// GetUserAccess returns the current roles and permissions for userID using read-through caching.
//
// Stale write-back is prevented with a per-user version counter shared through cache.Cache, so the
// guarantee holds across instances on the redis driver: the version is read before loading from the
// database and the result is stored only if no invalidation bumped the version in between.
func (s *AuthorizationService) GetUserAccess(ctx context.Context, userID uuid.UUID) (UserAccess, error) {
	key := userCacheKey(userID)
	useCache := s.cache.backend != nil && !database.InTx(ctx)
	if useCache {
		// The read is version-checked: an entry stamped with an older version is a miss even if the
		// invalidation's delete failed, so revocations apply immediately once the bump succeeded.
		raw, err := s.cache.backend.GetIfCounter(ctx, userCacheVersionKey(userID), key)
		if err == nil {
			var cached UserAccess
			if unmarshalErr := json.Unmarshal(raw, &cached); unmarshalErr == nil {
				return ensureNonNilSlices(cached), nil
			}
		} else if !errors.Is(err, cache.ErrNotFound) {
			s.cache.log.Warn("access cache get failed, falling back to database", "user_id", userID, "error", err)
		}
	}

	var (
		version    cache.Counter
		versionErr error
	)
	if useCache {
		version, versionErr = s.cache.backend.Counter(ctx, userCacheVersionKey(userID))
		if versionErr != nil {
			s.cache.log.Warn("access cache version read failed; skipping write-back", "user_id", userID, "error", versionErr)
		}
	}

	ua, err := s.store.GetUserAccessData(ctx, userID)
	if err != nil {
		return UserAccess{}, apperr.Internal(fmt.Errorf("load user access %s: %w", userID, err))
	}
	result := ensureNonNilSlices(ua)

	if useCache && versionErr == nil {
		if encoded, marshalErr := json.Marshal(result); marshalErr == nil {
			if _, setErr := s.cache.backend.SetIfCounter(
				ctx, userCacheVersionKey(userID), version.Value, key, encoded, userAccessCacheTTL,
			); setErr != nil {
				s.cache.log.Warn("access cache set failed", "user_id", userID, "error", setErr)
			}
		}
	}
	return result, nil
}

// PermissionCodes returns effective permission codes without exposing role data.
func (s *AuthorizationService) PermissionCodes(ctx context.Context, userID uuid.UUID) ([]string, error) {
	ua, err := s.GetUserAccess(ctx, userID)
	return ua.Permissions, err
}

// HasPermission reports whether userID currently holds permissionCode.
func (s *AuthorizationService) HasPermission(ctx context.Context, userID uuid.UUID, permissionCode string) (bool, error) {
	ua, err := s.GetUserAccess(ctx, userID)
	if err != nil {
		return false, err
	}
	return slices.Contains(ua.Permissions, permissionCode), nil
}

// scheduleCacheInvalidate defers permission cache eviction until after the enclosing transaction commits,
// bounding cache operations with a short timeout so remote backends cannot stall HTTP responses.
func (s *userAccessCache) scheduleCacheInvalidate(txCtx context.Context, userIDs ...uuid.UUID) {
	if len(userIDs) == 0 {
		return
	}
	idsCopy := slices.Clone(userIDs)
	database.AfterCommit(txCtx, func() {
		invCtx, cancel := context.WithTimeout(context.WithoutCancel(txCtx), cacheInvalidateTimeout)
		defer cancel()
		s.invalidateUserCache(invCtx, idsCopy...)
	})
}

// invalidateUserCache removes cached roles and permissions for the provided user IDs.
// Bumping the per-user version is what invalidates (reads and write-backs are version-checked);
// deleting the entries afterwards only reclaims space. Both run as batched round trips.
func (s *userAccessCache) invalidateUserCache(ctx context.Context, userIDs ...uuid.UUID) {
	if s.backend == nil || len(userIDs) == 0 {
		return
	}
	versionKeys := make([]string, 0, len(userIDs))
	keys := make([]string, 0, len(userIDs))
	for _, id := range query.DedupeUUIDs(userIDs) {
		if id == uuid.Nil {
			continue
		}
		versionKeys = append(versionKeys, userCacheVersionKey(id))
		keys = append(keys, userCacheKey(id))
	}
	if len(keys) == 0 {
		return
	}

	bumpErr := s.backend.IncrMany(ctx, versionKeys, userAccessVersionTTL)
	if bumpErr != nil {
		s.log.Warn("access cache version bump failed; falling back to delete", "count", len(keys), "error", bumpErr)
	}
	for start := 0; start < len(keys); start += cacheDeleteChunkSize {
		end := min(start+cacheDeleteChunkSize, len(keys))
		if err := s.backend.Delete(ctx, keys[start:end]...); err != nil {
			if bumpErr != nil {
				// Neither invalidation path succeeded: revoked permissions may be served until the
				// entry TTL (userAccessCacheTTL) expires.
				s.log.Error("access cache invalidation failed; stale permissions possible until ttl",
					"count", end-start, "ttl", userAccessCacheTTL, "error", err)
			} else {
				s.log.Warn("access cache delete failed after version bump", "count", end-start, "error", err)
			}
		}
	}
}

func userCacheKey(userID uuid.UUID) string {
	return "access:user:" + userID.String()
}

// userCacheVersionKey is the per-user invalidation counter guarding write-back of userCacheKey.
func userCacheVersionKey(userID uuid.UUID) string {
	return "access:user:" + userID.String() + ":ver"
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
