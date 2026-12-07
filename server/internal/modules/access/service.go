package access

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/database"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/authctx"
)

const (
	auditStatusSuccess = "success"

	catalogSyncAdvisoryLockKey = int64(0x7469616e73687504)
)

// Service wires the access capabilities and coordinates their startup synchronization.
type Service struct {
	catalog       catalogStore
	tx            TxRunner
	roles         RoleService
	authorization *AuthorizationService
	menus         MenuService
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

func newServiceWithStore(s accessStores, d ServiceDeps) *Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	mutations := mutationSupport{tx: d.Tx, audit: d.Audit}
	cached := &userAccessCache{backend: d.Cache, log: log}
	authorization := &AuthorizationService{store: s, cache: cached}
	return &Service{
		catalog:       s,
		tx:            d.Tx,
		authorization: authorization,
		roles: RoleService{
			mutationSupport:       mutations,
			store:                 s,
			i18n:                  d.I18n,
			invalidateAfterCommit: cached.scheduleCacheInvalidate,
		},
		menus: MenuService{
			mutationSupport: mutations,
			store:           s,
			getUserAccess:   authorization.GetUserAccess,
			i18n:            d.I18n,
			log:             log,
		},
	}
}

// Roles returns the role management and assignment capability.
func (s *Service) Roles() *RoleService { return &s.roles }

// Authorization returns the read-only authorization capability.
func (s *Service) Authorization() *AuthorizationService { return s.authorization }

// Menus returns the menu management and navigation capability.
func (s *Service) Menus() *MenuService { return &s.menus }

// SyncCatalog synchronizes permissions, system role grants and menus atomically.
func (s *Service) SyncCatalog(ctx context.Context) error {
	return withinTx(ctx, s.tx, func(txCtx context.Context) error {
		// Serialize concurrent instance startups so catalog upserts never interleave.
		if err := database.AcquireAdvisoryXactLock(txCtx, catalogSyncAdvisoryLockKey); err != nil {
			return apperr.Internal(err)
		}
		perms := Catalog()
		for _, p := range perms {
			if err := s.catalog.UpsertPermission(txCtx, p); err != nil {
				return apperr.Internal(fmt.Errorf("upsert permission %s: %w", p.Code, err))
			}
		}
		if err := s.roles.syncSystemRoles(txCtx, perms); err != nil {
			return err
		}
		return s.menus.syncSystemMenus(txCtx)
	})
}

// mutationSupport keeps audit entries in the same transaction as role and menu writes.
type mutationSupport struct {
	tx    TxRunner
	audit auditlog.Recorder
}

func (s mutationSupport) recordAudit(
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

func withinTx(ctx context.Context, tx TxRunner, fn func(ctx context.Context) error) error {
	if tx == nil {
		return apperr.Internal(errors.New("access service: tx runner not configured"))
	}
	err := tx.WithinTx(ctx, fn)
	if err != nil {
		if _, ok := apperr.As(err); !ok {
			return apperr.Internal(err)
		}
	}
	return err
}
