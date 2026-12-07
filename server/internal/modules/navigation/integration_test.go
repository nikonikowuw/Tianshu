package navigation

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/config"
	"tianshu/internal/platform/database"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/platform/logger"
	"tianshu/internal/shared/apperr"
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

	schema := "navigation_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	if err := bundle.RegisterFS("navigation", LocalesFS, "locales"); err != nil {
		t.Fatalf("RegisterFS() error = %v", err)
	}
	return bundle
}

func TestNavigationMenusPostgresIntegration(t *testing.T) {
	pool := openIsolatedTestPool(t)
	txMgr := database.NewTxManager(pool)
	bundle := newTestBundle(t)

	// Seed FK targets from the fixture, not from another business module.
	permCodes := map[string]bool{"users:read": true, "audit:read": true}
	for _, def := range SystemMenus() {
		if def.PermissionCode != "" {
			permCodes[def.PermissionCode] = true
		}
	}
	for code := range permCodes {
		if _, err := pool.Exec(t.Context(), `INSERT INTO permissions (code, module, name_key, description_key) VALUES ($1, 'test', 'TEST_NAME', 'TEST_DESC')`, code); err != nil {
			t.Fatalf("seed permission %q: %v", code, err)
		}
	}
	menuUserID := uuid.New()
	grants := []string{"users:read"}
	svc := NewService(pool, ServiceDeps{
		Tx: txMgr, I18n: bundle, Log: logger.New("test", "error", io.Discard),
		Permissions: permissionReaderFunc(func(_ context.Context, id uuid.UUID) ([]string, error) {
			if id == menuUserID {
				return grants, nil
			}
			return nil, nil
		}),
		Catalog: PermissionCatalogFunc(func(code string) bool { return permCodes[code] }),
	})
	if err := svc.SyncSystemMenus(t.Context()); err == nil {
		t.Fatal("SyncSystemMenus without a transaction unexpectedly succeeded")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Code != apperr.CodeInternal {
		t.Fatalf("SyncSystemMenus without transaction error = %v", err)
	}
	seedErr := errors.New("abort startup seed")
	if err := txMgr.WithinTx(t.Context(), func(ctx context.Context) error {
		if err := svc.SyncSystemMenus(ctx); err != nil {
			return err
		}
		return seedErr
	}); !errors.Is(err, seedErr) {
		t.Fatalf("startup seed rollback error = %v, want %v", err, seedErr)
	}
	if tree, err := svc.ListMenuTree(t.Context()); err != nil || len(tree) != 0 {
		t.Fatalf("aborted seed persisted outside caller transaction: %v, %v", tree, err)
	}
	if err := txMgr.WithinTx(t.Context(), svc.SyncSystemMenus); err != nil {
		t.Fatalf("SyncSystemMenus() error = %v", err)
	}

	// Customize a system menu's icon/visibility and re-run SyncSystemMenus: customizations and bilingual title_key must survive.
	tree, err := svc.ListMenuTree(t.Context())
	if err != nil || len(tree) < 2 {
		t.Fatalf("ListMenuTree() = %+v, err = %v", tree, err)
	}
	sysGeneral := tree[0]
	zhTitle := bundle.Translate(i18n.LangZhCN, sysGeneral.TitleKey, nil)
	customIcon := "Compass"
	hidden := false
	patchedSys, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID:  sysGeneral.ID,
		Title:   &zhTitle,
		Icon:    &customIcon,
		Visible: &hidden,
	})
	if err != nil {
		t.Fatalf("UpdateMenu(sysGeneral) error = %v", err)
	}
	if patchedSys.Title != "" || patchedSys.Icon != customIcon || patchedSys.Visible {
		t.Fatalf("unexpected patched system menu: %+v", patchedSys)
	}
	if err := txMgr.WithinTx(t.Context(), svc.SyncSystemMenus); err != nil {
		t.Fatalf("second SyncSystemMenus() error = %v", err)
	}
	reloadedTree, err := svc.ListMenuTree(t.Context())
	if err != nil {
		t.Fatalf("ListMenuTree() after resync error = %v", err)
	}
	if reloadedTree[0].Icon != customIcon || reloadedTree[0].Visible || reloadedTree[0].Title != "" {
		t.Fatalf("SyncSystemMenus overwrote system menu customizations: %+v", reloadedTree[0])
	}

	// Unique code constraint, child delete protection, and ON DELETE SET NULL on permissions FK.
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO permissions (code, module, name_key, description_key)
		VALUES ('temp:perm', 'access', 'TEMP_NAME', 'TEMP_DESC')
	`); err != nil {
		t.Fatalf("seed temp permission: %v", err)
	}

	dirA, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:      MenuTypeDirectory,
		Code:      "it_dir_a",
		Title:     "Dir A",
		SortOrder: 50,
		Visible:   true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(dirA): %v", err)
	}
	dirB, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:      MenuTypeDirectory,
		Code:      "it_dir_b",
		Title:     "Dir B",
		SortOrder: 60,
		Visible:   true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(dirB): %v", err)
	}

	// Duplicate menu code -> 409 MENUS_CODE_CONFLICT.
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:    MenuTypeDirectory,
		Code:    "it_dir_a",
		Title:   "Dup Dir A",
		Visible: true,
	}); err == nil {
		t.Fatal("expected MENUS_CODE_CONFLICT")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Code != ErrCodeMenuCodeConflict {
		t.Fatalf("duplicate menu code err = %v, want MENUS_CODE_CONFLICT", err)
	}

	// Verify ON DELETE SET NULL on menus.permission_code when a deprecated permission row is removed.
	leafID := uuid.Must(uuid.NewV7())
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO menus (id, parent_id, type, code, title, path, permission_code, visible, status)
		VALUES ($1, $2, 'menu', 'it_leaf_perm', 'Leaf Perm', '/it-leaf', 'temp:perm', true, 'active')
	`, leafID, dirA.ID); err != nil {
		t.Fatalf("insert leaf menu with temp:perm: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `DELETE FROM permissions WHERE code = 'temp:perm'`); err != nil {
		t.Fatalf("delete temp:perm: %v", err)
	}
	var nullablePerm *string
	if err := pool.QueryRow(t.Context(), `SELECT permission_code FROM menus WHERE id = $1`, leafID).Scan(&nullablePerm); err != nil {
		t.Fatalf("scan leaf permission_code: %v", err)
	}
	if nullablePerm != nil {
		t.Fatalf("expected permission_code SET NULL after permission delete, got %v", *nullablePerm)
	}

	// DeleteMenu on dirA while leaf exists -> 409 MENUS_HAS_CHILDREN; after deleting leaf, dirA can stay for concurrency test.
	if err := svc.DeleteMenu(t.Context(), DeleteMenuInput{MenuID: dirA.ID}); err == nil {
		t.Fatal("expected MENUS_HAS_CHILDREN")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Code != ErrCodeMenuHasChildren {
		t.Fatalf("DeleteMenu(dirA with child) err = %v, want MENUS_HAS_CHILDREN", err)
	}
	if err := svc.DeleteMenu(t.Context(), DeleteMenuInput{MenuID: leafID}); err != nil {
		t.Fatalf("DeleteMenu(leafID) err = %v", err)
	}

	// ReorderMenus rolls back earlier updates when a subsequent item is missing.
	missingID := uuid.Must(uuid.NewV7())
	_, err = svc.ReorderMenus(t.Context(), ReorderMenusInput{
		Items: []ReorderMenuItem{
			{ID: dirA.ID, ParentID: nil, SortOrder: 999},
			{ID: missingID, ParentID: nil, SortOrder: 1},
		},
	})
	if appErr, ok := apperr.As(err); !ok || appErr.Code != ErrCodeMenuNotFound {
		t.Fatalf("ReorderMenus(missing) err = %v, want MENUS_NOT_FOUND", err)
	}
	var dirASort int32
	if err := pool.QueryRow(t.Context(), `SELECT sort_order FROM menus WHERE id = $1`, dirA.ID).Scan(&dirASort); err != nil {
		t.Fatalf("query dirA sort_order: %v", err)
	}
	if dirASort != 50 {
		t.Fatalf("ReorderMenus did not roll back sort_order: got %d, want 50", dirASort)
	}

	// Concurrent mutual reparenting (A -> parent B vs B -> parent A) must be serialized by
	// pg_advisory_xact_lock(menuTreeAdvisoryLockKey) so exactly one succeeds and one returns 409 MENUS_CYCLE_DETECTED.
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-barrier
		_, errs[0] = svc.UpdateMenu(t.Context(), UpdateMenuInput{
			MenuID:   dirA.ID,
			ParentID: &dirB.ID,
		})
	}()
	go func() {
		defer wg.Done()
		<-barrier
		_, errs[1] = svc.UpdateMenu(t.Context(), UpdateMenuInput{
			MenuID:   dirB.ID,
			ParentID: &dirA.ID,
		})
	}()
	close(barrier)
	wg.Wait()

	successCount := 0
	cycleCount := 0
	for _, e := range errs {
		if e == nil {
			successCount++
			continue
		}
		if appErr, ok := apperr.As(e); ok && appErr.Code == ErrCodeMenuCycleDetected {
			cycleCount++
		} else {
			t.Fatalf("unexpected concurrent UpdateMenu error: %v", e)
		}
	}
	if successCount != 1 || cycleCount != 1 {
		t.Fatalf("concurrent mutual reparent results: success=%d cycle=%d (errs=%v); want 1 and 1", successCount, cycleCount, errs)
	}

	// PostgreSQL-backed navigation respects ordering, visibility and injected permission reads.
	customDir, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:      MenuTypeDirectory,
		Code:      "it_nav_dir",
		Title:     "Nav Dir",
		SortOrder: 5,
		Visible:   true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(customDir): %v", err)
	}
	emptyDir, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:      MenuTypeDirectory,
		Code:      "it_empty_dir",
		Title:     "Empty Dir",
		SortOrder: 6,
		Visible:   true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(emptyDir): %v", err)
	}
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &emptyDir.ID,
		Type:           MenuTypeMenu,
		Code:           "it_hidden_leaf",
		Title:          "Hidden Leaf",
		Path:           "/hidden",
		PermissionCode: "users:read",
		SortOrder:      1,
		Visible:        false,
	}); err != nil {
		t.Fatalf("CreateMenu(hidden): %v", err)
	}
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &customDir.ID,
		Type:           MenuTypeMenu,
		Code:           "it_disabled_leaf",
		Title:          "Disabled Leaf",
		Path:           "/disabled",
		PermissionCode: "users:read",
		SortOrder:      1,
		Visible:        true,
		Status:         MenuStatusDisabled,
	}); err != nil {
		t.Fatalf("CreateMenu(disabled): %v", err)
	}
	activeLeaf, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &customDir.ID,
		Type:           MenuTypeMenu,
		Code:           "it_active_leaf",
		Title:          "Active Leaf",
		Path:           "/active",
		PermissionCode: "users:read",
		SortOrder:      2,
		Visible:        true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(activeLeaf): %v", err)
	}
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &activeLeaf.ID,
		Type:           MenuTypeButton,
		Code:           "it_active_btn",
		Title:          "Active Btn",
		PermissionCode: "users:read",
		Visible:        true,
	}); err != nil {
		t.Fatalf("CreateMenu(button): %v", err)
	}
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &customDir.ID,
		Type:           MenuTypeMenu,
		Code:           "it_audit_leaf",
		Title:          "Audit Leaf",
		Path:           "/audit-custom",
		PermissionCode: "audit:read",
		SortOrder:      1,
		Visible:        true,
	}); err != nil {
		t.Fatalf("CreateMenu(auditLeaf): %v", err)
	}

	userTree, err := svc.ListUserMenuTree(t.Context(), menuUserID)
	if err != nil {
		t.Fatalf("ListUserMenuTree() error = %v", err)
	}
	// First root should be customDir (sortOrder=5); emptyDir (only hidden child) must be pruned.
	if len(userTree) == 0 || userTree[0].Code != customDir.Code {
		t.Fatalf("unexpected first user menu root: %+v", userTree)
	}
	if len(userTree[0].Children) != 1 || userTree[0].Children[0].Code != activeLeaf.Code || len(userTree[0].Children[0].Children) != 0 {
		t.Fatalf("expected only activeLeaf with button pruned, got %+v", userTree[0].Children)
	}
	for _, root := range userTree {
		if root.Code == emptyDir.Code {
			t.Fatalf("empty directory %s should have been pruned", emptyDir.Code)
		}
	}

	// A fresh permission projection reveals the newly permitted node in sort order.
	grants = []string{"users:read", "audit:read"}
	updatedUserTree, err := svc.ListUserMenuTree(t.Context(), menuUserID)
	if err != nil {
		t.Fatalf("ListUserMenuTree() after grant update error = %v", err)
	}
	if len(updatedUserTree[0].Children) != 2 || updatedUserTree[0].Children[0].Code != "it_audit_leaf" || updatedUserTree[0].Children[1].Code != activeLeaf.Code {
		t.Fatalf("unexpected user menu children after permission expansion: %+v", updatedUserTree[0].Children)
	}
}
