package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
		Tx: tx, PermissionCodes: rbac.Authorization().PermissionCodes, IsPermissionCode: access.IsValidPermissionCode,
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
		Tx: app.tx, PermissionCodes: rbac.Authorization().PermissionCodes, IsPermissionCode: access.IsValidPermissionCode,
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
