package app_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tianshu/internal/app"
	"tianshu/internal/platform/config"
)

const modulePrefix = "tianshu/"

func shouldSkipDir(name string) bool {
	return name == ".git" || name == "tmp" || name == "bin" || name == "vendor"
}

// TestArchitectureBoundaries enforces package dependency direction, module encapsulation, init bans, and //go:embed allowlist.
func TestArchitectureBoundaries(t *testing.T) {
	serverRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve server root: %v", err)
	}

	fset := token.NewFileSet()
	err = filepath.WalkDir(serverRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		rel, err := filepath.Rel(serverRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)

		fileAST, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Errorf("parse %s: %v", relSlash, err)
			return nil
		}

		checkEmbedAllowlist(t, relSlash, fileAST)
		checkModuleStoreEncapsulation(t, relSlash, fileAST)
		checkModuleInitForbidden(t, relSlash, fileAST)
		checkModuleFlatLayout(t, relSlash)
		checkNoDirectPgxTxOutsidePlatform(t, relSlash, fileAST)
		checkModuleTxOnlyInService(t, relSlash, fileAST)
		return nil
	})
	if err != nil {
		t.Fatalf("walk server root: %v", err)
	}
}

func checkModuleStoreEncapsulation(t *testing.T, relPath string, fileAST *ast.File) {
	t.Helper()
	if !strings.HasPrefix(relPath, "internal/modules/") || strings.Contains(relPath, "/internal/dbgen/") {
		return
	}
	for _, decl := range fileAST.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && (d.Name.Name == "NewStore" || d.Name.Name == "NewPGStore") {
				t.Errorf("%s must not export %s (store must stay private inside module)", relPath, d.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && (ts.Name.Name == "Store" || ts.Name.Name == "PGStore") {
					t.Errorf("%s must not export %s (store must stay private inside module)", relPath, ts.Name.Name)
				}
			}
		}
	}
}

func checkModuleInitForbidden(t *testing.T, relPath string, fileAST *ast.File) {
	t.Helper()
	if !strings.HasPrefix(relPath, "internal/modules/") || strings.Contains(relPath, "/internal/dbgen/") {
		return
	}
	for _, decl := range fileAST.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "init" {
			t.Errorf("%s must not define func init() inside a business module", relPath)
		}
	}
}

func checkModuleFlatLayout(t *testing.T, relPath string) {
	t.Helper()
	if !strings.HasPrefix(relPath, "internal/modules/") {
		return
	}
	parts := strings.Split(relPath, "/")
	// Allowed layouts:
	// - internal/modules/<domain>/<file>.go (len == 4)
	// - internal/modules/<domain>/internal/dbgen/<file>.go (len == 6)
	if len(parts) == 4 {
		return
	}
	if len(parts) == 6 && parts[3] == "internal" && parts[4] == "dbgen" {
		return
	}
	t.Errorf("%s sits in an unexpected module subpackage (only internal/dbgen is allowed inside a module)", relPath)
}

func checkNoDirectPgxTxOutsidePlatform(t *testing.T, relPath string, fileAST *ast.File) {
	t.Helper()
	if strings.HasPrefix(relPath, "internal/platform/database/") ||
		(strings.HasPrefix(relPath, "internal/modules/") && strings.Contains(relPath, "/internal/dbgen/")) {
		return
	}

	pgxAliases := make(map[string]bool)
	for _, imp := range fileAST.Imports {
		if strings.Trim(imp.Path.Value, `"`) != "github.com/jackc/pgx/v5" {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "." {
				t.Errorf("%s must not dot-import github.com/jackc/pgx/v5", relPath)
				continue
			}
			if imp.Name.Name != "_" {
				pgxAliases[imp.Name.Name] = true
			}
		} else {
			pgxAliases["pgx"] = true
		}
	}

	ast.Inspect(fileAST, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if ident, ok := node.X.(*ast.Ident); ok && pgxAliases[ident.Name] &&
				(node.Sel.Name == "Tx" || node.Sel.Name == "TxOptions") {
				t.Errorf("%s must not reference %s.%s directly (use database.TxManager / database.Executor)", relPath, ident.Name, node.Sel.Name)
			}
		case *ast.CallExpr:
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "BeginTx", "Begin", "BeginTxFunc", "BeginFunc":
					t.Errorf("%s must not call .%s(...) directly outside internal/platform/database", relPath, sel.Sel.Name)
				}
			}
		}
		return true
	})
}

func checkModuleTxOnlyInService(t *testing.T, relPath string, fileAST *ast.File) {
	t.Helper()
	isModule := strings.HasPrefix(relPath, "internal/modules/") && !strings.Contains(relPath, "/internal/dbgen/")
	isApp := strings.HasPrefix(relPath, "internal/app/")
	if !isModule && !isApp {
		return
	}
	fileName := filepath.Base(relPath)
	if isModule && isModuleServiceFile(fileName) {
		return
	}
	ast.Inspect(fileAST, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			switch node.Sel.Name {
			case "WithinTx", "WithinReadTx":
				t.Errorf("%s must not reference .%s outside module service*.go", relPath, node.Sel.Name)
			case "withinTx", "runInTx":
				if isModule {
					t.Errorf("%s must not reference .%s outside service*.go", relPath, node.Sel.Name)
				}
			}
		case *ast.CallExpr:
			if ident, ok := ast.Unparen(node.Fun).(*ast.Ident); ok && isModule {
				if ident.Name == "withinTx" || ident.Name == "runInTx" {
					t.Errorf("%s must not call %s(...) outside service*.go", relPath, ident.Name)
				}
			}
		}
		return true
	})
}

func checkEmbedAllowlist(t *testing.T, relPath string, fileAST *ast.File) {
	t.Helper()
	var embedDirectives []string
	for _, group := range fileAST.Comments {
		for _, comment := range group.List {
			if !strings.HasPrefix(comment.Text, "//go:embed") {
				continue
			}
			embedDirectives = append(embedDirectives, comment.Text)
		}
	}
	if len(embedDirectives) == 0 {
		return
	}

	allowed := relPath == "internal/webui/webui.go" ||
		strings.HasPrefix(relPath, "migrations/") ||
		strings.HasPrefix(relPath, "internal/platform/i18n/") ||
		isModuleLocalesFile(relPath)

	if !allowed {
		t.Errorf("%s uses //go:embed outside allowed locations", relPath)
		return
	}
	if isModuleLocalesFile(relPath) {
		for _, directive := range embedDirectives {
			pattern := strings.TrimSpace(strings.TrimPrefix(directive, "//go:embed"))
			if pattern != "locales/*.toml" {
				t.Errorf("%s must only embed locales/*.toml, got %q", relPath, directive)
			}
		}
	}
}

func isModuleLocalesFile(relPath string) bool {
	parts := strings.Split(relPath, "/")
	return len(parts) == 4 && parts[0] == "internal" && parts[1] == "modules" && parts[3] == "locales.go"
}

func TestPackageDependencyDirection(t *testing.T) {
	serverRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve server root: %v", err)
	}

	fset := token.NewFileSet()
	err = filepath.WalkDir(serverRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		rel, err := filepath.Rel(serverRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)

		fileAST, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("parse %s: %v", relSlash, err)
			return nil
		}

		for _, spec := range fileAST.Imports {
			imp := strings.Trim(spec.Path.Value, `"`)
			verifyImportRule(t, relSlash, imp)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk server root: %v", err)
	}
}

func verifyImportRule(t *testing.T, relPath, imp string) {
	t.Helper()

	switch {
	case strings.HasPrefix(relPath, "internal/webui/"):
		if strings.Contains(imp, ".") || strings.HasPrefix(imp, modulePrefix) {
			t.Errorf("webui package %s must only import Go stdlib, got %q", relPath, imp)
		}
	case strings.HasPrefix(relPath, "internal/shared/"):
		if strings.HasPrefix(imp, modulePrefix+"internal/platform/") ||
			strings.HasPrefix(imp, modulePrefix+"internal/modules/") ||
			imp == modulePrefix+"internal/app" ||
			imp == modulePrefix+"internal/webui" ||
			imp == "github.com/gin-gonic/gin" ||
			imp == "github.com/jackc/pgx/v5" ||
			strings.HasPrefix(imp, "github.com/jackc/pgx/v5/") {
			t.Errorf("shared package %s must remain a framework-free leaf, got %q", relPath, imp)
		}
	case strings.HasPrefix(relPath, "internal/platform/"):
		if strings.HasPrefix(imp, modulePrefix+"internal/modules/") ||
			imp == modulePrefix+"internal/app" ||
			imp == modulePrefix+"internal/webui" {
			t.Errorf("platform package %s must not import modules, app, or webui, got %q", relPath, imp)
		}
	case strings.HasPrefix(relPath, "internal/modules/"):
		if imp == modulePrefix+"internal/app" || imp == modulePrefix+"internal/webui" {
			t.Errorf("module file %s must not import app or webui, got %q", relPath, imp)
		}
		curDomain := strings.Split(relPath, "/")[2]
		if rest, ok := strings.CutPrefix(imp, modulePrefix+"internal/modules/"); ok {
			targetDomain := strings.Split(rest, "/")[0]
			if targetDomain != curDomain {
				t.Errorf("module %s (%s) must not import sibling module %s", curDomain, relPath, targetDomain)
			}
		}
		fileName := filepath.Base(relPath)
		dbgenPkg := modulePrefix + "internal/modules/" + curDomain + "/internal/dbgen"
		if imp == dbgenPkg && !isModuleStoreFile(fileName) && !strings.HasPrefix(relPath, "internal/modules/"+curDomain+"/internal/dbgen/") {
			t.Errorf("module file %s must not import %s directly (encapsulate SQL behind store*.go)", relPath, dbgenPkg)
		}
		if imp == "github.com/gin-gonic/gin" && !isModuleHTTPFile(fileName) {
			t.Errorf("module non-HTTP file %s must not import %q (keep HTTP concerns in handler/router/request/middleware)", relPath, imp)
		}
	case strings.HasPrefix(relPath, "cmd/server/"):
		if strings.HasPrefix(imp, modulePrefix+"internal/modules/") || imp == modulePrefix+"internal/webui" {
			t.Errorf("cmd/server (%s) must wire via internal/app, not import %q", relPath, imp)
		}
	}
}

func isModuleServiceFile(fileName string) bool {
	return fileName == "service.go" || (len(fileName) > len("service_.go") && strings.HasPrefix(fileName, "service_") && strings.HasSuffix(fileName, ".go"))
}

func isModuleStoreFile(fileName string) bool {
	return fileName == "store.go" || (len(fileName) > len("store_.go") && strings.HasPrefix(fileName, "store_") && strings.HasSuffix(fileName, ".go"))
}

func isModuleHTTPFile(fileName string) bool {
	return fileName == "handler.go" ||
		fileName == "router.go" ||
		fileName == "request.go" ||
		fileName == "middleware.go"
}

func TestAppAPINotFoundReturnsJSON(t *testing.T) {
	cfg := config.Default()
	cfg.App.Env = "test"
	cfg.Storage.LocalRoot = t.TempDir()

	application, err := app.New(t.Context(), cfg, app.Options{SkipDB: true})
	if err != nil {
		t.Fatalf("app.New() error = %v", err)
	}
	defer func() { _ = application.Close(t.Context()) }()

	for _, target := range []string{
		"/api",
		"/api/v1/not-found",
		"//api/v1/not-found",
		"/./api/v1/not-found",
		"/api/v1/../v1/not-found",
	} {
		t.Run("api_not_found_"+target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			application.Engine().ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s status = %d, want 404", target, rec.Code)
			}
			if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("GET %s Content-Type = %q, want application/json", target, rec.Header().Get("Content-Type"))
			}
			if rec.Header().Get("X-Request-Id") == "" {
				t.Fatalf("GET %s missing X-Request-Id header", target)
			}
		})
	}

	t.Run("spa_fallback_does_not_return_json_404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/users/123", nil)
		rec := httptest.NewRecorder()
		application.Engine().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK && rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET /users/123 status = %d, want 200 or 503", rec.Code)
		}
		if strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("GET /users/123 unexpectedly returned JSON Content-Type = %q", rec.Header().Get("Content-Type"))
		}
	})
}

// TestAppNoAdapterBackfill forbids late-binding cross-module adapters in internal/app production code
// (e.g. `adapter.svc = authSvc` after construction). The runtime object graph must be a DAG built in
// topological order; see .trellis/spec/backend/architecture.md §2 "跨模块协作方式".
func TestAppNoAdapterBackfill(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal/app: %v", err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fileAST, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, pos := range findAdapterBackfills(fset, fileAST) {
			t.Errorf("%s: adapter dependency backfilled after construction; split a store-only capability "+
				"(e.g. auth.SessionRegistry / files.AvatarGateway) and construct it first instead", pos)
		}
	}
}

func TestFindAdapterBackfillsDetectsViolation(t *testing.T) {
	const src = `package app
func wire() {
	adapter := &identitySessionAdapter{}
	adapter.svc = nil
	ok := &identitySessionAdapter{svc: nil}
	_ = ok
}`
	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if got := findAdapterBackfills(fset, fileAST); len(got) != 1 {
		t.Fatalf("findAdapterBackfills() = %v, want exactly 1 violation", got)
	}
}

// findAdapterBackfills reports assignments of the form `<expr>.svc = ...`, the field every
// internal/app adapter uses to hold its wrapped module service.
func findAdapterBackfills(fset *token.FileSet, fileAST *ast.File) []token.Position {
	var out []token.Position
	ast.Inspect(fileAST, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "svc" {
				out = append(out, fset.Position(assign.Pos()))
			}
		}
		return true
	})
	return out
}
