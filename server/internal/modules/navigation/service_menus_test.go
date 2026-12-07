package navigation

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/platform/database"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/platform/logger"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/authctx"
)

func TestMenuTreeLifecycleAndGuards(t *testing.T) {

	bundle := newTestBundle(t)
	userID := uuid.New()
	svc := newSeededTestService(t, bundle, map[uuid.UUID][]string{userID: {"users:read"}})

	tree, err := svc.ListMenuTree(t.Context())
	if err != nil {
		t.Fatalf("ListMenuTree: %v", err)
	}
	if len(tree) != 2 {
		t.Fatalf("expected 2 root directories, got %d", len(tree))
	}

	// Root button creation must be rejected with 422 parentId: MENUS_INVALID_PARENT.
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:    MenuTypeButton,
		Code:    "root_btn",
		Title:   "Root Button",
		Visible: true,
	}); err == nil {
		t.Fatal("expected 422 when creating root button")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || len(appErr.Fields) == 0 || appErr.Fields[0].Message != ErrCodeMenuInvalidParent {
		t.Fatalf("unexpected root button error: %+v", err)
	}

	// Invalid menu code uses ACCESS_INVALID_MENU_CODE; overlong icon uses ACCESS_INVALID_MENU_ICON.
	if _, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:    MenuTypeDirectory,
		Code:    "1bad",
		Title:   "Bad Code",
		Icon:    strings.Repeat("x", 65),
		Visible: true,
	}); err == nil {
		t.Fatal("expected validation failure for bad code and icon")
	} else if appErr, ok := apperr.As(err); !ok || len(appErr.Fields) != 2 || appErr.Fields[0].Message != ErrCodeInvalidMenuCode || appErr.Fields[1].Message != ErrCodeInvalidMenuIcon {
		t.Fatalf("unexpected field errors: %+v", err)
	}

	dir, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:      MenuTypeDirectory,
		Code:      "custom_dir",
		Title:     "Custom Dir",
		SortOrder: 30,
		Visible:   true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(dir): %v", err)
	}

	// Cannot change childless root directory type to button.
	btnType := MenuTypeButton
	if _, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID: dir.ID,
		Type:   &btnType,
	}); err == nil {
		t.Fatal("expected 422 when changing root directory type to button")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Field != "type" || appErr.Fields[0].Message != ErrCodeMenuInvalidParent {
		t.Fatalf("unexpected error changing root type to button: %+v", err)
	}

	// Duplicate code returns 409 MENUS_CODE_CONFLICT.
	_, err = svc.CreateMenu(t.Context(), CreateMenuInput{
		Type:    MenuTypeDirectory,
		Code:    "custom_dir",
		Title:   "Dup",
		Visible: true,
	})
	assertAppErrCode(t, err, ErrCodeMenuCodeConflict)

	page, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &dir.ID,
		Type:           MenuTypeMenu,
		Code:           "custom_page",
		Title:          "Custom Page",
		Path:           "/custom",
		Icon:           "Box",
		PermissionCode: "users:read",
		SortOrder:      10,
		Visible:        true,
	})
	if err != nil {
		t.Fatalf("CreateMenu(page): %v", err)
	}

	btn, err := svc.CreateMenu(t.Context(), CreateMenuInput{
		ParentID:       &page.ID,
		Type:           MenuTypeButton,
		Code:           "custom_export_btn",
		Title:          "Export",
		PermissionCode: "users:read",
		Visible:        false,
	})
	if err != nil {
		t.Fatalf("CreateMenu(button): %v", err)
	}

	// Moving a button node to root via UpdateMenu(ClearParent) or ReorderMenus must fail with 422 MENUS_INVALID_PARENT.
	if _, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID:      btn.ID,
		ClearParent: true,
	}); err == nil {
		t.Fatal("expected 422 when clearing button parent")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Message != ErrCodeMenuInvalidParent {
		t.Fatalf("unexpected ClearParent error on button: %+v", err)
	}
	if _, err := svc.ReorderMenus(t.Context(), ReorderMenusInput{
		Items: []ReorderMenuItem{{ID: btn.ID, ParentID: nil, SortOrder: 1}},
	}); err == nil {
		t.Fatal("expected 422 when reordering button to root")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Message != ErrCodeMenuInvalidParent {
		t.Fatalf("unexpected ReorderMenus root button error: %+v", err)
	}

	// Changing custom menu code returns 422 ACCESS_MENU_CODE_IMMUTABLE; empty custom title returns 422 ACCESS_INVALID_MENU_TITLE.
	newCode := "renamed_page"
	if _, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{MenuID: page.ID, Code: &newCode}); err == nil {
		t.Fatal("expected 422 when changing custom menu code")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Message != ErrCodeMenuCodeImmutable {
		t.Fatalf("unexpected custom menu code error: %+v", err)
	}
	emptyTitle := "   "
	if _, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{MenuID: page.ID, Title: &emptyTitle}); err == nil {
		t.Fatal("expected 422 for blank custom menu title")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Message != ErrCodeInvalidMenuTitle {
		t.Fatalf("unexpected blank title error: %+v", err)
	}

	// System menu code modification returns 409 MENUS_SYSTEM_IMMUTABLE.
	sysMenu := tree[0]
	hackedCode := "hacked_dir"
	_, err = svc.UpdateMenu(t.Context(), UpdateMenuInput{MenuID: sysMenu.ID, Code: &hackedCode})
	assertAppErrCode(t, err, ErrCodeMenuSystemImmutable)

	// Editing a system menu while passing its default translated title keeps Title="" (bilingual preserved),
	// while explicit custom title overrides and empty string resets back to Title="".
	zhGeneral := bundle.Translate(i18n.LangZhCN, sysMenu.TitleKey, nil)
	newIcon := "FolderKanban"
	preserved, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID: sysMenu.ID,
		Title:  &zhGeneral,
		Icon:   &newIcon,
	})
	if err != nil {
		t.Fatalf("UpdateMenu(system preserve title_key): %v", err)
	}
	if preserved.Title != "" || preserved.Icon != newIcon {
		t.Fatalf("expected Title='' and Icon=%q, got Title=%q Icon=%q", newIcon, preserved.Title, preserved.Icon)
	}

	customSysTitle := "Workspace"
	overridden, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID: sysMenu.ID,
		Title:  &customSysTitle,
	})
	if err != nil || overridden.Title != customSysTitle {
		t.Fatalf("UpdateMenu(system custom title) = %+v, err = %v", overridden, err)
	}
	resetTitle := ""
	restored, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID: sysMenu.ID,
		Title:  &resetTitle,
	})
	if err != nil || restored.Title != "" {
		t.Fatalf("UpdateMenu(system reset title) = %+v, err = %v", restored, err)
	}

	// Cannot delete directory while it still has children.
	assertAppErrCode(t, svc.DeleteMenu(t.Context(), DeleteMenuInput{MenuID: dir.ID}), ErrCodeMenuHasChildren)

	// Cannot delete system menu.
	assertAppErrCode(t, svc.DeleteMenu(t.Context(), DeleteMenuInput{MenuID: tree[0].ID}), ErrCodeMenuSystemImmutable)

	// Cannot reparent dir under its own child (cycle).
	_, err = svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID:   dir.ID,
		ParentID: &page.ID,
	})
	assertAppErrCode(t, err, ErrCodeMenuCycleDetected)

	// Changing button type to directory under a menu parent attributes error to "type".
	dirType := MenuTypeDirectory
	if _, err := svc.UpdateMenu(t.Context(), UpdateMenuInput{
		MenuID: btn.ID,
		Type:   &dirType,
	}); err == nil {
		t.Fatal("expected 422 when changing button under menu to directory")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Field != "type" || appErr.Fields[0].Message != ErrCodeMenuInvalidParent {
		t.Fatalf("unexpected error changing button type under menu: %+v", err)
	}

	// ReorderMenus rejects duplicate IDs with ACCESS_DUPLICATE_MENU_ID.
	if _, err := svc.ReorderMenus(t.Context(), ReorderMenusInput{
		Items: []ReorderMenuItem{
			{ID: dir.ID, SortOrder: 1},
			{ID: dir.ID, SortOrder: 2},
		},
	}); err == nil {
		t.Fatalf("expected 422 for duplicate reorder items")
	} else if appErr, ok := apperr.As(err); !ok || appErr.Status != http.StatusUnprocessableEntity || appErr.Fields[0].Message != ErrCodeDuplicateMenuReorder {
		t.Fatalf("expected 422 %s, got %v", ErrCodeDuplicateMenuReorder, err)
	}

	// User without dashboard:read sees pruned tree.
	userTree, err := svc.ListUserMenuTree(t.Context(), userID)
	if err != nil {
		t.Fatalf("ListUserMenuTree: %v", err)
	}
	if len(userTree) != 2 {
		t.Fatalf("expected 2 visible directories for viewer, got %d", len(userTree))
	}

	reordered, err := svc.ReorderMenus(t.Context(), ReorderMenusInput{
		Items: []ReorderMenuItem{{ID: dir.ID, ParentID: nil, SortOrder: 1}},
	})
	if err != nil {
		t.Fatalf("ReorderMenus: %v", err)
	}
	if reordered[0].Code != "custom_dir" {
		t.Fatalf("expected custom_dir first after reorder, got %s", reordered[0].Code)
	}
}

func TestNavigationOwnedSystemMenuLocalesComplete(t *testing.T) {
	bundle := newTestBundle(t)
	for _, menu := range SystemMenus() {
		// Permission button labels are asserted end-to-end in
		// server/internal/app/navigation_locales_test.go where the assembled bundle is available.
		if !strings.HasPrefix(menu.TitleKey, "ACCESS_MENU_") {
			continue
		}
		for _, lang := range []string{i18n.LangZhCN, i18n.LangEnUS} {
			if got := bundle.Translate(lang, menu.TitleKey, nil); got == "" || got == menu.TitleKey {
				t.Errorf("missing navigation translation for %s (%s)", menu.TitleKey, lang)
			}
		}
	}
}

func TestMenuHTTPRoutesContract(t *testing.T) {
	bundle := newTestBundle(t)
	adminUser, rolesReadOnlyUser, noPermUser := uuid.New(), uuid.New(), uuid.New()
	permissions := map[uuid.UUID][]string{
		adminUser:         {"menus:read", "menus:create", "menus:update", "menus:delete"},
		rolesReadOnlyUser: {"roles:read"},
	}
	svc := newSeededTestService(t, bundle, permissions)
	engine, err := httpserver.NewEngine(httpserver.Options{
		Env:    "test",
		Logger: logger.New("test", "error", io.Discard),
		I18n:   bundle,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	var currentUser uuid.UUID
	api := engine.Group("/api/v1")
	api.Use(func(c *gin.Context) {
		if currentUser == uuid.Nil {
			_ = c.Error(apperr.Unauthorized(apperr.CodeUnauthorized))
			c.Abort()
			return
		}
		c.Request = c.Request.WithContext(authctx.WithIdentity(c.Request.Context(), authctx.Identity{
			UserID:    currentUser,
			SessionID: uuid.New(),
		}))
		c.Next()
	})

	requireAny := func(codes ...string) gin.HandlerFunc {
		return func(c *gin.Context) {
			for _, code := range codes {
				if slices.Contains(permissions[currentUser], code) {
					c.Next()
					return
				}
			}
			_ = c.Error(apperr.Forbidden(apperr.CodeForbidden))
			c.Abort()
		}
	}

	var inactive bool
	NewHandler(svc, bundle).RegisterRoutes(api, RoutePermissions{
		RequireRead:   requireAny("menus:read", "roles:read"),
		RequireCreate: requireAny("menus:create"),
		RequireUpdate: requireAny("menus:update"),
		RequireDelete: requireAny("menus:delete"),
		RequireActiveCaller: func(c *gin.Context) {
			if inactive {
				_ = c.Error(apperr.Unauthorized(apperr.CodeUnauthorized))
				c.Abort()
				return
			}
			c.Next()
		},
	})

	doReq := func(method, path string, body any, lang string) *httptest.ResponseRecorder {
		var buf io.Reader
		if rawStr, ok := body.(string); ok {
			buf = strings.NewReader(rawStr)
		} else if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal request body: %v", err)
			}
			buf = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if lang != "" {
			req.Header.Set("Accept-Language", lang)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	// 401 when unauthenticated.
	currentUser = uuid.Nil
	assertErrorContract(t, doReq(http.MethodGet, "/api/v1/menus/tree", nil, "en-US"), http.StatusUnauthorized, apperr.CodeUnauthorized)

	// 403 when lacking both menus:read and roles:read.
	currentUser = noPermUser
	assertErrorContract(t, doReq(http.MethodGet, "/api/v1/menus/tree", nil, "en-US"), http.StatusForbidden, apperr.CodeForbidden)
	if rec := doReq(http.MethodGet, "/api/v1/menus/user", nil, "zh-CN"); rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /menus/user = %d, want 200", rec.Code)
	}

	// User holding roles:read (without menus:read) can GET /menus/tree, but cannot POST /menus.
	currentUser = rolesReadOnlyUser
	if rec := doReq(http.MethodGet, "/api/v1/menus/tree", nil, "en-US"); rec.Code != http.StatusOK {
		t.Fatalf("roles:read GET /menus/tree = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	assertErrorContract(t, doReq(http.MethodPost, "/api/v1/menus", map[string]any{"type": "directory", "code": "denied", "title": "Denied"}, "en-US"), http.StatusForbidden, apperr.CodeForbidden)

	currentUser = adminUser

	inactive = true
	for _, route := range menuWriteRoutes() {
		assertErrorContract(t, doReq(route.method, route.path, nil, "en-US"), http.StatusUnauthorized, apperr.CodeUnauthorized)
	}
	inactive = false
	// Malformed JSON -> 400 BAD_REQUEST.
	assertErrorContract(t, doReq(http.MethodPost, "/api/v1/menus", `{"type":`, "en-US"), http.StatusBadRequest, apperr.CodeBadRequest)

	rec := doReq(http.MethodGet, "/api/v1/menus/tree", nil, "zh-CN")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("GET /menus/tree = %d, X-Request-Id=%q", rec.Code, rec.Header().Get("X-Request-Id"))
	}
	var treeBody struct {
		Items []struct {
			ID       string `json:"id"`
			Code     string `json:"code"`
			Title    string `json:"title"`
			Icon     string `json:"icon"`
			Children []struct {
				ID    string `json:"id"`
				Code  string `json:"code"`
				Title string `json:"title"`
			} `json:"children"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &treeBody); err != nil {
		t.Fatalf("decode zh-CN menu tree: %v", err)
	}
	wantZhGeneral := bundle.Translate(i18n.LangZhCN, "ACCESS_MENU_DIR_GENERAL", nil)
	if len(treeBody.Items) < 2 || treeBody.Items[0].Title != wantZhGeneral {
		t.Fatalf("unexpected zh-CN tree: %s", rec.Body.String())
	}

	// Editing a system menu's icon in zh-CN (sending its zh-CN title) preserves en-US localization!
	sysDirID := treeBody.Items[0].ID
	patchSysRec := doReq(http.MethodPatch, "/api/v1/menus/"+sysDirID, map[string]any{
		"title": treeBody.Items[0].Title,
		"icon":  "Compass",
	}, "zh-CN")
	if patchSysRec.Code != http.StatusOK {
		t.Fatalf("PATCH system menu icon = %d, body = %s", patchSysRec.Code, patchSysRec.Body.String())
	}
	recEnTree := doReq(http.MethodGet, "/api/v1/menus/tree", nil, "en-US")
	var enTreeBody struct {
		Items []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Icon  string `json:"icon"`
		} `json:"items"`
	}
	if err := json.Unmarshal(recEnTree.Body.Bytes(), &enTreeBody); err != nil {
		t.Fatalf("decode en-US menu tree: %v", err)
	}
	wantEnGeneral := bundle.Translate(i18n.LangEnUS, "ACCESS_MENU_DIR_GENERAL", nil)
	if enTreeBody.Items[0].Title != wantEnGeneral || enTreeBody.Items[0].Icon != "Compass" {
		t.Fatalf("system menu lost en-US translation after zh-CN edit: %+v", enTreeBody.Items[0])
	}

	// Attempting to change system menu code via PATCH returns 409 MENUS_SYSTEM_IMMUTABLE.
	sysCodeRec := doReq(http.MethodPatch, "/api/v1/menus/"+sysDirID, map[string]any{
		"code": "tampered_code",
	}, "en-US")
	assertErrorContract(t, sysCodeRec, http.StatusConflict, ErrCodeMenuSystemImmutable)

	// Root button via HTTP POST returns 422 with localized field error.
	rootBtnRec := doReq(http.MethodPost, "/api/v1/menus", map[string]any{
		"type":  "button",
		"code":  "orphan_btn",
		"title": "Orphan",
	}, "en-US")
	assertValidationFields(t, rootBtnRec, "parentId")

	// Malformed or Nil UUID on PATCH /menus/:id -> 422 VALIDATION_FAILED (id)
	assertValidationFields(t, doReq(http.MethodPatch, "/api/v1/menus/bad-uuid", map[string]any{"title": "X"}, "en-US"), "id")
	assertValidationFields(t, doReq(http.MethodPatch, "/api/v1/menus/"+uuid.Nil.String(), map[string]any{"title": "X"}, "en-US"), "id")

	// NUL byte in POST /menus title -> 422 VALIDATION_FAILED
	assertValidationFields(t, doReq(http.MethodPost, "/api/v1/menus", map[string]any{
		"type":  "directory",
		"code":  "nul_dir",
		"title": "Bad\x00Title",
	}, "en-US"), "title")

	// Empty reorder items -> 422; multiple invalid reorder items report indexed paths.
	assertValidationFields(t, doReq(http.MethodPut, "/api/v1/menus/reorder", map[string]any{"items": []any{}}, "en-US"), "items")
	assertValidationFields(t, doReq(http.MethodPut, "/api/v1/menus/reorder", map[string]any{
		"items": []map[string]any{
			{"id": "bad-uuid", "parentId": nil, "sortOrder": 1},
			{"id": sysDirID, "parentId": "not-a-uuid", "sortOrder": 2},
		},
	}, "en-US"), "items[0].id", "items[1].parentId")

	// POST /menus creates 201 under first directory.
	parentID := treeBody.Items[0].ID
	rec = doReq(http.MethodPost, "/api/v1/menus", map[string]any{
		"parentId": parentID,
		"type":     "menu",
		"code":     "reports",
		"title":    "Reports",
		"path":     "/reports",
		"visible":  true,
	}, "en-US")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /menus = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID       string  `json:"id"`
		ParentID *string `json:"parentId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created menu: %v", err)
	}
	if created.ParentID == nil || *created.ParentID != parentID {
		t.Fatalf("expected parentId %s, got %v", parentID, created.ParentID)
	}

	// PATCH /menus/:id with explicit "parentId": null moves child menu back to root.
	rec = doReq(http.MethodPatch, "/api/v1/menus/"+created.ID, map[string]any{
		"parentId": nil,
	}, "en-US")
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /menus/:id parentId=null = %d, body = %s", rec.Code, rec.Body.String())
	}
	var patched struct {
		ParentID *string `json:"parentId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &patched); err != nil {
		t.Fatalf("decode patched menu: %v", err)
	}
	if patched.ParentID != nil {
		t.Fatalf("expected parentId cleared to nil, got %v", *patched.ParentID)
	}

	// PUT /menus/reorder returns 200.
	rec = doReq(http.MethodPut, "/api/v1/menus/reorder", map[string]any{
		"items": []map[string]any{
			{"id": created.ID, "parentId": nil, "sortOrder": 5},
		},
	}, "en-US")
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /menus/reorder = %d, body = %s", rec.Code, rec.Body.String())
	}

	// DELETE /menus/:id returns 204.
	rec = doReq(http.MethodDelete, "/api/v1/menus/"+created.ID, nil, "en-US")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /menus/:id = %d, want 204", rec.Code)
	}
}

func TestBuildMenuTreeBreaksCyclicDatabaseRows(t *testing.T) {
	rootID := uuid.Must(uuid.NewV7())
	childID := uuid.Must(uuid.NewV7())
	log := logger.New("test", "error", io.Discard)

	// Pure cycle with no root (a <-> b) terminates cleanly with empty tree.
	pureCycle := []Menu{
		{ID: rootID, ParentID: &childID, Type: MenuTypeDirectory, Code: "a"},
		{ID: childID, ParentID: &rootID, Type: MenuTypeDirectory, Code: "b"},
	}
	if tree := buildMenuTree(pureCycle, log); len(tree) != 0 {
		t.Fatalf("expected 0 roots for pure cyclic rows, got %d", len(tree))
	}

	// Self-referencing row (a -> a) also terminates cleanly without recursion overflow.
	selfCycle := []Menu{
		{ID: rootID, ParentID: &rootID, Type: MenuTypeDirectory, Code: "self"},
	}
	if tree := buildMenuTree(selfCycle, log); len(tree) != 0 {
		t.Fatalf("expected 0 roots for self-cyclic row, got %d", len(tree))
	}
}

func TestRegisterRoutesNilGuardFailsClosed(t *testing.T) {
	bundle := newTestBundle(t)
	for _, missing := range []string{"permission", "active caller"} {
		t.Run(missing, func(t *testing.T) {
			engine, err := httpserver.NewEngine(httpserver.Options{Env: "test", Logger: logger.New("test", "error", io.Discard), I18n: bundle})
			if err != nil {
				t.Fatal(err)
			}
			// A nil service exposes any guard that incorrectly lets a request reach a handler.
			allow := func(c *gin.Context) { c.Next() }
			perms := RoutePermissions{RequireActiveCaller: allow}
			wantStatus, wantCode := http.StatusForbidden, apperr.CodeForbidden
			routes := menuWriteRoutes()
			if missing == "active caller" {
				perms = RoutePermissions{RequireRead: allow, RequireCreate: allow, RequireUpdate: allow, RequireDelete: allow}
				wantStatus, wantCode = http.StatusUnauthorized, apperr.CodeUnauthorized
			} else {
				routes = append(routes, menuTestRoute{http.MethodGet, "/api/v1/menus/tree"})
			}
			NewHandler(nil, bundle).RegisterRoutes(engine.Group("/api/v1"), perms)
			for _, route := range routes {
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(route.method, route.path, nil))
				assertErrorContract(t, rec, wantStatus, wantCode)
			}
		})
	}
}

type menuTestRoute struct{ method, path string }

func menuWriteRoutes() []menuTestRoute {
	return []menuTestRoute{
		{http.MethodPost, "/api/v1/menus"},
		{http.MethodPut, "/api/v1/menus/reorder"},
		{http.MethodPatch, "/api/v1/menus/00000000-0000-4000-8000-000000000001"},
		{http.MethodDelete, "/api/v1/menus/00000000-0000-4000-8000-000000000001"},
	}
}

func newSeededTestService(t *testing.T, bundle *i18n.Bundle, grants map[uuid.UUID][]string) *Service {
	t.Helper()
	svc := newServiceWithStore(newFakeStore(), ServiceDeps{
		Tx: fakeTxRunner{}, I18n: bundle, Log: logger.New("test", "error", io.Discard),
		Permissions: permissionReaderFunc(func(_ context.Context, id uuid.UUID) ([]string, error) { return grants[id], nil }),
		Catalog:     PermissionCatalogFunc(func(code string) bool { return code == "users:read" }),
	})
	if err := svc.seedSystemMenus(t.Context()); err != nil {
		t.Fatalf("seed fake menu store: %v", err)
	}
	return svc
}

type fakeTxRunner struct{}

func (fakeTxRunner) WithinTx(ctx context.Context, fn func(context.Context) error) error {
	return database.WithSimulatedTx(ctx, fn)
}

func assertErrorContract(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) map[string]any {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("missing X-Request-Id header on status %d", wantStatus)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode error body: %v (body=%s)", err, rec.Body.String())
	}
	if _, hasReqID := payload["request_id"]; hasReqID {
		t.Fatalf("error body must not duplicate request_id: %v", payload)
	}
	if _, hasReqID := payload["requestId"]; hasReqID {
		t.Fatalf("error body must not duplicate requestId: %v", payload)
	}
	if gotCode, _ := payload["code"].(string); gotCode != wantCode {
		t.Fatalf("error code = %q, want %q (body=%s)", gotCode, wantCode, rec.Body.String())
	}
	msg, _ := payload["message"].(string)
	if msg == "" || msg == wantCode {
		t.Fatalf("expected localized error message, got %q", msg)
	}
	if wantStatus != http.StatusUnprocessableEntity {
		if _, hasErrors := payload["errors"]; hasErrors {
			t.Fatalf("non-422 error body must not contain errors field: %v", payload)
		}
	}
	return payload
}

func assertValidationFields(t *testing.T, rec *httptest.ResponseRecorder, wantFields ...string) {
	t.Helper()
	payload := assertErrorContract(t, rec, http.StatusUnprocessableEntity, apperr.CodeValidationFailed)
	rawErrs, ok := payload["errors"].([]any)
	if !ok || len(rawErrs) == 0 {
		t.Fatalf("expected non-empty 422 errors array, got %v", payload["errors"])
	}
	gotFields := make(map[string]string, len(rawErrs))
	for _, item := range rawErrs {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("unexpected field error item: %#v", item)
		}
		field, _ := entry["field"].(string)
		msg, _ := entry["message"].(string)
		if field == "" || msg == "" {
			t.Fatalf("field error missing field or message: %#v", entry)
		}
		if strings.HasPrefix(msg, "VALIDATION_") || strings.HasPrefix(msg, "ACCESS_") || strings.HasPrefix(msg, "MENUS_") {
			t.Fatalf("field %q message was not translated: %q", field, msg)
		}
		gotFields[field] = msg
	}
	for _, want := range wantFields {
		if _, exists := gotFields[want]; !exists {
			t.Fatalf("expected validation error for field %q, got fields %v", want, gotFields)
		}
	}
}

func assertAppErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", wantCode)
	}
	appErr, ok := apperr.As(err)
	if !ok {
		t.Fatalf("expected apperr.Error %s, got %T: %v", wantCode, err, err)
	}
	if appErr.Code != wantCode {
		t.Fatalf("error code = %s, want %s", appErr.Code, wantCode)
	}
}
