package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/navigation"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/database"
	"tianshu/migrations"
)

func openCatalogTestPool(t *testing.T) *pgxpool.Pool {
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

	schema := "catalog_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

func TestStartupCatalogsRollBackTogether(t *testing.T) {
	pool := openCatalogTestPool(t)
	ctx := t.Context()
	tx := database.NewTxManager(pool)
	rbac := access.NewService(pool, access.ServiceDeps{Tx: tx})
	menus := navigation.NewService(pool, navigation.ServiceDeps{
		Tx: tx, Permissions: rbac.Authorization(), Catalog: navigation.PermissionCatalogFunc(access.IsValidPermissionCode),
	})

	// Block only the final built-in node so both domains have already attempted writes.
	defs := navigation.SystemMenus()
	_, err := pool.Exec(ctx, `ALTER TABLE menus ADD CONSTRAINT test_block_seed CHECK (code <> '`+defs[len(defs)-1].Code+`')`)
	if err != nil {
		t.Fatalf("install seed failure: %v", err)
	}
	if err := syncStartupCatalogs(ctx, tx, rbac, menus); err == nil || !strings.Contains(err.Error(), "sync system menus") {
		t.Fatalf("syncStartupCatalogs() error = %v, want menu sync failure", err)
	}
	var permissions, roles, grants, menuCount int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM permissions), (SELECT count(*) FROM roles),
		(SELECT count(*) FROM role_permissions), (SELECT count(*) FROM menus)`).Scan(&permissions, &roles, &grants, &menuCount); err != nil {
		t.Fatal(err)
	}
	if permissions != 0 || roles != 0 || grants != 0 || menuCount != 0 {
		t.Fatalf("partial seed committed: permissions=%d roles=%d grants=%d menus=%d", permissions, roles, grants, menuCount)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE menus DROP CONSTRAINT test_block_seed`); err != nil {
		t.Fatal(err)
	}
	if err := syncStartupCatalogs(ctx, tx, rbac, menus); err != nil {
		t.Fatalf("retry startup seed: %v", err)
	}
}

func TestNavigationVisibilityDoesNotGrantOrRevokeAPIAccess(t *testing.T) {
	pool := openCatalogTestPool(t)
	app, mem := buildWiredTestAppWithPool(t, nil, pool)
	ctx := t.Context()
	rbac := access.NewService(pool, access.ServiceDeps{Tx: app.tx, Cache: mem})
	menus := navigation.NewService(pool, navigation.ServiceDeps{
		Tx: app.tx, Permissions: rbac.Authorization(), Catalog: navigation.PermissionCatalogFunc(access.IsValidPermissionCode),
	})
	userID := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, email, password_hash, display_name, status)
		VALUES ($1, 'nav_viewer', 'nav@example.test', 'unused', 'Viewer', 'active')`, userID); err != nil {
		t.Fatal(err)
	}
	role, err := rbac.Roles().CreateRole(ctx, access.CreateRoleInput{
		Code: "navigation_viewer", Name: "Navigation viewer", Permissions: []string{access.PermRolesRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rbac.Roles().AssignRoleByCode(ctx, userID, role.Code); err != nil {
		t.Fatal(err)
	}
	menu, err := menus.CreateMenu(ctx, navigation.CreateMenuInput{
		Type: navigation.MenuTypeMenu, Code: "rbac_navigation_probe", Title: "Roles", Path: "/roles",
		PermissionCode: access.PermRolesRead, Visible: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := app.jwt.SignWithUsername(userID, uuid.New(), "nav_viewer")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		app.Engine().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("GET %s = %d, want %d: %s", path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	assertMenu := func(want bool) {
		t.Helper()
		var response struct {
			Items []struct {
				Code string `json:"code"`
			} `json:"items"`
		}
		if err := json.Unmarshal(get("/api/v1/menus/user", http.StatusOK).Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range response.Items {
			found = found || item.Code == menu.Code
		}
		if found != want {
			t.Fatalf("menu visible = %v, want %v", found, want)
		}
	}
	setVisible := func(visible bool) {
		t.Helper()
		if _, err := menus.UpdateMenu(ctx, navigation.UpdateMenuInput{MenuID: menu.ID, Visible: &visible}); err != nil {
			t.Fatal(err)
		}
	}

	assertMenu(true)
	get("/api/v1/roles", http.StatusOK)
	setVisible(false)
	assertMenu(false)
	get("/api/v1/roles", http.StatusOK)
	setVisible(true)
	assertMenu(true)

	empty := []string{}
	if _, err := rbac.Roles().UpdateRole(ctx, access.UpdateRoleInput{RoleID: role.ID, Permissions: &empty}); err != nil {
		t.Fatal(err)
	}
	assertMenu(false)
	get("/api/v1/roles", http.StatusForbidden)
}

// waitForCondition polls cond until it reports true or the deadline expires. It waits on an
// observable condition instead of sleeping for a fixed duration, so it stays fast when the
// condition is already met and fails loudly when it never materializes.
func waitForCondition(t *testing.T, timeout time.Duration, cond func(ctx context.Context) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := cond(ctx)
		if err != nil {
			t.Fatalf("wait for condition: %v", err)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("condition not satisfied within %s", timeout)
		case <-ticker.C:
		}
	}
}

// TestStartupCatalogsHoldAdvisoryLockAcrossPhases pins the invariant that the advisory lock taken
// by access.SyncCatalog is still held while navigation seeds menus. Both phases share the single
// transaction opened by syncStartupCatalogs, so the lock must outlive the permission phase. If menu
// seeding were split into its own transaction, the lock would already be free while the menu insert
// is still blocked, and a concurrent startup could interleave catalog and menu writes.
func TestStartupCatalogsHoldAdvisoryLockAcrossPhases(t *testing.T) {
	pool := openCatalogTestPool(t)
	ctx := t.Context()
	tx := database.NewTxManager(pool)
	rbac := access.NewService(pool, access.ServiceDeps{Tx: tx})
	menus := navigation.NewService(pool, navigation.ServiceDeps{
		Tx: tx, Permissions: rbac.Authorization(), Catalog: navigation.PermissionCatalogFunc(access.IsValidPermissionCode),
	})

	blocker, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire blocking connection: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = blocker.Exec(cleanupCtx, "ROLLBACK")
		blocker.Release()
	})
	if _, err := blocker.Exec(ctx, "BEGIN"); err != nil {
		t.Fatalf("begin blocking transaction: %v", err)
	}
	if _, err := blocker.Exec(ctx, "LOCK TABLE menus IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock menus: %v", err)
	}

	syncCtx, cancelSync := context.WithTimeout(ctx, 30*time.Second)
	defer cancelSync()
	syncErr := make(chan error, 1)
	go func() { syncErr <- syncStartupCatalogs(syncCtx, tx, rbac, menus) }()

	// The menu insert cannot proceed while the table lock is held, so a backend waiting on the
	// menus relation proves seeding has already reached the navigation phase.
	var seedPID int32
	waitForCondition(t, 10*time.Second, func(ctx context.Context) (bool, error) {
		err := pool.QueryRow(ctx, `
			SELECT a.pid
			FROM pg_stat_activity a
			JOIN pg_locks l ON l.pid = a.pid
			WHERE a.datname = current_database()
			  AND l.locktype = 'relation'
			  AND l.relation = to_regclass('menus')
			  AND NOT l.granted
			LIMIT 1`).Scan(&seedPID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	})

	// access.SyncCatalog takes a transaction-scoped advisory lock on
	// access/service.go:22 catalogSyncAdvisoryLockKey = int64(0x7469616e73687504).
	// The value is duplicated here on purpose: it is the only observable witness that the lock is
	// still held, because a transaction lock released at commit leaves no other trace.
	const catalogLockKey = int64(0x7469616e73687504)
	var catalogLocked bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE pid = $1
			  AND locktype = 'advisory'
			  AND objsubid = 1
			  AND granted
			  AND classid::bigint * 4294967296 + objid::bigint = $2
		)`, seedPID, catalogLockKey).Scan(&catalogLocked); err != nil {
		t.Fatalf("inspect advisory locks of the seeding backend: %v", err)
	}
	if !catalogLocked {
		t.Fatal("catalog advisory lock released while menu seeding is still blocked; startup phases must share one transaction")
	}

	if _, err := blocker.Exec(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("release blocking transaction: %v", err)
	}
	if err := <-syncErr; err != nil {
		t.Fatalf("syncStartupCatalogs() error = %v, want nil once the table lock is released", err)
	}

	var menuCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM menus`).Scan(&menuCount); err != nil {
		t.Fatalf("count menus: %v", err)
	}
	if want := len(navigation.SystemMenus()); menuCount != want {
		t.Fatalf("menus seeded = %d, want %d", menuCount, want)
	}
}
