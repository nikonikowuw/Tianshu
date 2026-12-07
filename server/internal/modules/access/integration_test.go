package access_test

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/modules/access"
	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/database"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/platform/logger"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/pagination"
	"tianshu/migrations"
)

func openIsolatedTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	dsn, dsnExplicit := os.LookupEnv("TIANSHU_TEST_DSN")
	if !dsnExplicit {
		dsn = config.Default().Database.DSN
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		if dsnExplicit {
			t.Fatalf("postgres unavailable: %v", err)
		}
		t.Skipf("postgres unavailable: %v", err)
	}
	if err := adminPool.Ping(ctx); err != nil {
		adminPool.Close()
		if dsnExplicit {
			t.Fatalf("postgres ping failed: %v", err)
		}
		t.Skipf("postgres ping failed: %v", err)
	}

	schema := "access_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = adminPool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		adminPool.Close()
	})

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("open schema pool: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := database.Migrate(ctx, pool, migrations.FS); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return pool
}

func newTestBundle(t *testing.T) *i18n.Bundle {
	t.Helper()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatalf("NewBundle() error = %v", err)
	}
	if err := bundle.RegisterFS("access", access.LocalesFS, "locales"); err != nil {
		t.Fatalf("RegisterFS() error = %v", err)
	}
	return bundle
}

func TestAccessRolesPostgresIntegration(t *testing.T) {
	pool := openIsolatedTestPool(t)
	txMgr := database.NewTxManager(pool)
	mem := cache.NewMemory()
	defer func() { _ = mem.Close() }()
	bundle := newTestBundle(t)

	svc := access.NewService(pool, access.ServiceDeps{
		Tx:    txMgr,
		Cache: mem,
		I18n:  bundle,
		Log:   logger.New("test", "error", io.Discard),
	})
	if err := svc.SyncCatalog(t.Context()); err != nil {
		t.Fatalf("SyncCatalog() error = %v", err)
	}

	// Seed real users to exercise user_roles FK constraints, rollback, and concurrency.
	userID := uuid.Must(uuid.NewV7())
	userTwoID := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO users (id, username, email, password_hash, display_name, status)
		VALUES
			($1, 'member_one', 'member1@example.com', 'hash', 'Member One', 'active'),
			($2, 'member_two', 'member2@example.com', 'hash', 'Member Two', 'active')
	`, userID, userTwoID); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	role, err := svc.Roles().CreateRole(t.Context(), access.CreateRoleInput{
		Code:        "qa_operator",
		Name:        "QA Operator",
		Description: "Can view users and audit logs",
		Permissions: []string{access.PermUsersRead, access.PermAuditRead},
		ActorID:     &userID,
	})
	if err != nil {
		t.Fatalf("CreateRole() error = %v", err)
	}
	if !slices.Equal(role.Permissions, []string{access.PermAuditRead, access.PermUsersRead}) {
		t.Fatalf("created permissions = %v", role.Permissions)
	}

	// Unique constraint on roles.code must map to ROLES_CODE_CONFLICT.
	_, err = svc.Roles().CreateRole(t.Context(), access.CreateRoleInput{
		Code: "qa_operator",
		Name: "Duplicate QA",
	})
	if appErr, ok := apperr.As(err); !ok || appErr.Code != access.ErrCodeRoleCodeConflict {
		t.Fatalf("duplicate code error = %v, want ROLES_CODE_CONFLICT", err)
	}

	// Assign role to user and warm permission cache.
	if err := svc.Roles().AssignRoleByCode(t.Context(), userID, role.Code); err != nil {
		t.Fatalf("AssignRoleByCode() error = %v", err)
	}
	canDelete, err := svc.Authorization().HasPermission(t.Context(), userID, access.PermUsersDelete)
	if err != nil || canDelete {
		t.Fatalf("before update HasPermission(users:delete) = %v, err = %v", canDelete, err)
	}

	// Outer transaction rollback must NOT evict cache or persist permission changes.
	abortErr := errors.New("abort outer tx")
	rbPerms := []string{access.PermUsersRead, access.PermUsersDelete}
	err = txMgr.WithinTx(t.Context(), func(txCtx context.Context) error {
		if _, uErr := svc.Roles().UpdateRole(txCtx, access.UpdateRoleInput{
			RoleID:      role.ID,
			Permissions: &rbPerms,
		}); uErr != nil {
			return uErr
		}
		allowed, accessErr := svc.Authorization().HasPermission(txCtx, userID, access.PermUsersDelete)
		if accessErr != nil || !allowed {
			return errors.New("authorization in the transaction did not see the pending grant")
		}
		return abortErr
	})
	if !errors.Is(err, abortErr) {
		t.Fatalf("outer rollback err = %v, want abortErr", err)
	}
	if _, getErr := mem.Get(t.Context(), "access:user:"+userID.String()); getErr != nil {
		t.Fatalf("cache was evicted despite transaction rollback: %v", getErr)
	}
	canDelete, err = svc.Authorization().HasPermission(t.Context(), userID, access.PermUsersDelete)
	if err != nil || canDelete {
		t.Fatalf("after rollback HasPermission(users:delete) = %v, err = %v; want false", canDelete, err)
	}

	persisted, err := svc.Roles().GetRole(t.Context(), role.ID)
	if err != nil || !slices.Equal(persisted.Permissions, role.Permissions) {
		t.Fatalf("stored grants after rollback = %v, err = %v; want %v", persisted.Permissions, err, role.Permissions)
	}

	// Committed UpdateRole invalidates cache immediately.
	nextPerms := []string{access.PermUsersRead, access.PermUsersDelete}
	nextName := "QA Lead"
	updated, err := svc.Roles().UpdateRole(t.Context(), access.UpdateRoleInput{
		RoleID:      role.ID,
		Name:        &nextName,
		Permissions: &nextPerms,
		ActorID:     &userID,
	})
	if err != nil {
		t.Fatalf("UpdateRole() error = %v", err)
	}
	if updated.UserCount != 1 || updated.PermissionCount != 2 {
		t.Fatalf("unexpected counts after update: %+v", updated)
	}

	canDelete, err = svc.Authorization().HasPermission(t.Context(), userID, access.PermUsersDelete)
	if err != nil || !canDelete {
		t.Fatalf("after update HasPermission(users:delete) = %v, err = %v; want true", canDelete, err)
	}
	canAudit, err := svc.Authorization().HasPermission(t.Context(), userID, access.PermAuditRead)
	if err != nil || canAudit {
		t.Fatalf("after update HasPermission(audit:read) = %v, err = %v; want false", canAudit, err)
	}

	// Localized sort=name places Super Administrator between QA Lead and Zeta Role in en-US.
	zeta, err := svc.Roles().CreateRole(t.Context(), access.CreateRoleInput{
		Code: "zeta_role",
		Name: "Zeta Role",
	})
	if err != nil {
		t.Fatalf("CreateRole(zeta_role) error = %v", err)
	}
	enCtx := i18n.WithLocale(t.Context(), i18n.LangEnUS)
	sortedEn, err := svc.Roles().ListRoles(enCtx, access.RoleListFilter{
		Pagination: pagination.Normalize(1, 20),
		Sort:       "name",
		Order:      "asc",
	})
	if err != nil {
		t.Fatalf("ListRoles(sort=name) error = %v", err)
	}
	gotCodes := []string{sortedEn.Items[0].Code, sortedEn.Items[1].Code, sortedEn.Items[2].Code}
	wantCodes := []string{"qa_operator", access.RoleCodeSuperAdmin, "zeta_role"}
	if !slices.Equal(gotCodes, wantCodes) {
		t.Fatalf("ListRoles(sort=name asc) = %v, want %v", gotCodes, wantCodes)
	}

	// Concurrent DeleteRole vs ReplaceUserRoles on zeta_role must serialize cleanly without orphan rows.
	start := make(chan struct{})
	var wg sync.WaitGroup
	var delErr, assignErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		delErr = svc.Roles().DeleteRole(t.Context(), access.DeleteRoleInput{RoleID: zeta.ID, ActorID: &userID})
	}()
	go func() {
		defer wg.Done()
		<-start
		assignErr = svc.Roles().ReplaceUserRoles(t.Context(), userTwoID, []uuid.UUID{zeta.ID})
	}()
	close(start)
	wg.Wait()

	if delErr == nil && assignErr == nil {
		t.Fatal("DeleteRole and ReplaceUserRoles cannot both succeed for the same role")
	}
	if delErr != nil {
		if appErr, ok := apperr.As(delErr); !ok || appErr.Code != access.ErrCodeRoleInUse {
			t.Fatalf("concurrent DeleteRole error = %v, want ROLES_IN_USE", delErr)
		}
	}
	if assignErr != nil {
		if appErr, ok := apperr.As(assignErr); !ok || appErr.Code != access.ErrCodeRoleNotFound {
			t.Fatalf("concurrent ReplaceUserRoles error = %v, want ACCESS_ROLE_NOT_FOUND", assignErr)
		}
	}

	// Concurrent ReplaceUserRoles calls for the same user must serialize via per-user advisory lock
	// so the final role assignment is one complete role set rather than a merged union.
	roleAlpha, err := svc.Roles().CreateRole(t.Context(), access.CreateRoleInput{
		Code:        "replace_alpha",
		Name:        "Replace Alpha",
		Permissions: []string{access.PermDashboardRead},
	})
	if err != nil {
		t.Fatalf("CreateRole(replace_alpha) error = %v", err)
	}
	roleBeta, err := svc.Roles().CreateRole(t.Context(), access.CreateRoleInput{
		Code:        "replace_beta",
		Name:        "Replace Beta",
		Permissions: []string{access.PermFilesRead},
	})
	if err != nil {
		t.Fatalf("CreateRole(replace_beta) error = %v", err)
	}
	replaceBarrier := make(chan struct{})
	var replaceWG sync.WaitGroup
	replaceErrs := make([]error, 2)
	replaceWG.Add(2)
	go func() {
		defer replaceWG.Done()
		<-replaceBarrier
		replaceErrs[0] = svc.Roles().ReplaceUserRoles(t.Context(), userTwoID, []uuid.UUID{roleAlpha.ID})
	}()
	go func() {
		defer replaceWG.Done()
		<-replaceBarrier
		replaceErrs[1] = svc.Roles().ReplaceUserRoles(t.Context(), userTwoID, []uuid.UUID{roleBeta.ID})
	}()
	close(replaceBarrier)
	replaceWG.Wait()
	if replaceErrs[0] != nil || replaceErrs[1] != nil {
		t.Fatalf("concurrent ReplaceUserRoles errors = %v", replaceErrs)
	}
	uaAfterReplace, err := svc.Authorization().GetUserAccess(t.Context(), userTwoID)
	if err != nil {
		t.Fatalf("GetUserAccess(userTwoID) error = %v", err)
	}
	if !slices.Equal(uaAfterReplace.Roles, []string{roleAlpha.Code}) && !slices.Equal(uaAfterReplace.Roles, []string{roleBeta.Code}) {
		t.Fatalf("concurrent ReplaceUserRoles produced merged/corrupted roles = %v", uaAfterReplace.Roles)
	}

	// Deleting role while assigned to userID must fail with ROLES_IN_USE.
	err = svc.Roles().DeleteRole(t.Context(), access.DeleteRoleInput{RoleID: role.ID, ActorID: &userID})
	if appErr, ok := apperr.As(err); !ok || appErr.Code != access.ErrCodeRoleInUse {
		t.Fatalf("DeleteRole(in-use) error = %v, want ROLES_IN_USE", err)
	}

	// Search with Chinese system role name.
	zhSuper := bundle.Translate(i18n.LangZhCN, "ACCESS_ROLE_SUPER_ADMIN_NAME", nil)
	listZh, err := svc.Roles().ListRoles(t.Context(), access.RoleListFilter{
		Pagination: pagination.Normalize(1, 20),
		Q:          zhSuper,
	})
	if err != nil {
		t.Fatalf("ListRoles(zh query) error = %v", err)
	}
	if listZh.Total != 1 || listZh.Items[0].Code != access.RoleCodeSuperAdmin {
		t.Fatalf("zh search result = %+v, want super_admin", listZh)
	}

	// Detach user and delete role cleanly.
	if _, err := pool.Exec(t.Context(), `DELETE FROM user_roles WHERE role_id = $1`, role.ID); err != nil {
		t.Fatalf("detach user_roles: %v", err)
	}
	if err := svc.Roles().DeleteRole(t.Context(), access.DeleteRoleInput{RoleID: role.ID, ActorID: &userID}); err != nil {
		t.Fatalf("DeleteRole(unused) error = %v", err)
	}
}
