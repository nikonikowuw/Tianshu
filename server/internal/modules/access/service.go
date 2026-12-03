package access

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/database"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/authctx"
)

const (
	auditStatusSuccess = "success"

	catalogSyncAdvisoryLockKey = int64(0x7469616e73687504)
)

// Service coordinates RBAC catalog seeding, role CRUD, role assignment, and cached permission checks.
type Service struct {
	store store
	tx    TxRunner
	cache cache.Cache
	i18n  *i18n.Bundle
	audit auditlog.Recorder
	log   *slog.Logger
}

// NewService creates a new access Service backed by PostgreSQL.
func NewService(pool *pgxpool.Pool, deps ...ServiceDeps) *Service {
	var d ServiceDeps
	if len(deps) > 0 {
		d = deps[0]
	}
	if d.Tx == nil && pool != nil {
		d.Tx = database.NewTxManager(pool)
	}
	return newServiceWithStore(newStore(pool), d)
}

func newServiceWithStore(s store, d ServiceDeps) *Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		store: s,
		tx:    d.Tx,
		cache: d.Cache,
		i18n:  d.I18n,
		audit: d.Audit,
		log:   log,
	}
}

// SyncCatalog idempotently upserts all declarative permissions and built-in system roles in one transaction.
func (s *Service) SyncCatalog(ctx context.Context) error {
	return s.withinTx(ctx, func(txCtx context.Context) error {
		// Serialize concurrent instance startups so catalog upserts never interleave.
		if err := database.AcquireAdvisoryXactLock(txCtx, catalogSyncAdvisoryLockKey); err != nil {
			return apperr.Internal(err)
		}
		perms := Catalog()
		for _, p := range perms {
			if err := s.store.UpsertPermission(txCtx, p); err != nil {
				return apperr.Internal(fmt.Errorf("upsert permission %s: %w", p.Code, err))
			}
		}

		for _, role := range SystemRoles() {
			newID, err := uuid.NewV7()
			if err != nil {
				return apperr.Internal(fmt.Errorf("generate role uuid: %w", err))
			}
			roleID, err := s.store.EnsureSystemRole(txCtx, newID, role)
			if err != nil {
				return apperr.Internal(fmt.Errorf("ensure system role %s: %w", role.Code, err))
			}
			if role.AllPermissions {
				for _, p := range perms {
					if err := s.store.GrantRolePermission(txCtx, roleID, p.Code); err != nil {
						return apperr.Internal(fmt.Errorf("grant %s to %s: %w", p.Code, role.Code, err))
					}
				}
			}
		}

		return s.syncSystemMenus(txCtx)
	})
}

// ListPermissionGroups returns the declarative permission catalog grouped by module.
func (s *Service) ListPermissionGroups() []PermissionGroupDef {
	return PermissionGroups()
}

func userRoleAdvisoryLockKey(userID uuid.UUID) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("tianshu:user_roles:"))
	_, _ = h.Write(userID[:])
	// Force MSB=1 so per-user lock keys live in negative int64 space and never collide with static keys.
	return int64(h.Sum64() | (uint64(1) << 63))
}

func (s *Service) recordAudit(
	ctx context.Context,
	actorID *uuid.UUID,
	actorUsername string,
	meta RequestMeta,
	resource string,
	action string,
	resourceID string,
	metadata map[string]any,
) error {
	if s.audit == nil {
		return nil
	}
	resolvedUsername := strings.TrimSpace(actorUsername)
	if resolvedUsername == "" {
		if id, ok := authctx.IdentityFromContext(ctx); ok && (actorID == nil || id.UserID == *actorID) {
			resolvedUsername = strings.TrimSpace(id.Username)
		}
	}
	if err := s.audit.Record(ctx, auditlog.Entry{
		ActorID:       actorID,
		ActorUsername: resolvedUsername,
		Action:        action,
		Resource:      resource,
		ResourceID:    resourceID,
		Status:        auditStatusSuccess,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
		Metadata:      metadata,
	}); err != nil {
		return apperr.Internal(fmt.Errorf("record audit %s: %w", action, err))
	}
	return nil
}

func (s *Service) withinTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if s.tx == nil {
		return apperr.Internal(errors.New("access service: tx runner not configured"))
	}
	err := s.tx.WithinTx(ctx, fn)
	if err != nil {
		if _, ok := apperr.As(err); !ok {
			return apperr.Internal(err)
		}
	}
	return err
}
