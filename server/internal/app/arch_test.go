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
	"slices"
	"strconv"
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
	var startupTxSelectors = make(map[*ast.SelectorExpr]bool)
	if relPath == "internal/app/service_catalog.go" {
		for _, decl := range fileAST.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != "syncStartupCatalogs" || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithinTx" {
					startupTxSelectors[sel] = true
				}
				return true
			})
		}
	}
	ast.Inspect(fileAST, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			switch node.Sel.Name {
			case "WithinTx", "WithinReadTx":
				if !startupTxSelectors[node] {
					t.Errorf("%s must not reference .%s outside module service*.go or the startup catalog coordinator", relPath, node.Sel.Name)
				}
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
		(len(fileName) > len("handler_.go") && strings.HasPrefix(fileName, "handler_") && strings.HasSuffix(fileName, ".go")) ||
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
			t.Errorf("%s: adapter dependency backfilled after construction; business modules must follow strict layered DAG boundaries", pos)
		}
	}
}

func TestFindAdapterBackfillsDetectsViolation(t *testing.T) {
	const src = `package app
func wire() {
	adapter := &setupAccountAdapter{}
	adapter.svc = nil
	accessAdapter := &accountAccessAdapter{svcAuth: nil}
	accessAdapter.svcAuth = nil
	ok := &setupAccountAdapter{svc: nil}
	_ = ok
}`
	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if got := findAdapterBackfills(fset, fileAST); len(got) != 2 {
		t.Fatalf("findAdapterBackfills() = %v, want 2 violations", got)
	}
}

// moduleLayers defines the strict domain dependency hierarchy for Tianshu.
// Every cross-module dependency edge (consumer -> provider) wired in internal/app MUST satisfy:
//
//	moduleLayers[consumer] > moduleLayers[provider]
//
// This enforces a strict module-level DAG and prevents both compile-time and runtime dependency cycles.
var moduleLayers = map[string]int{
	"audit":      0, // Layer 0: cross-cutting audit sink (zero business dependencies)
	"access":     1, // Layer 1: foundation RBAC domain
	"files":      1, // Layer 1: foundation object storage & media domain
	"navigation": 2, // Layer 2: menu ownership and permission-filtered navigation
	"account":    2, // Layer 2: core account, auth, session & profile domain
	"setup":      3, // Layer 3: bootstrap orchestration
	"dashboard":  3, // Layer 3: read-only aggregation
}

// TestModuleLayerDAG verifies that every module directory has a declared architectural layer
// and every cross-module dependency wired in internal/app points strictly downward.
func TestModuleLayerDAG(t *testing.T) {
	modulesRoot, err := filepath.Abs("../modules")
	if err != nil {
		t.Fatalf("resolve modules root: %v", err)
	}
	entries, err := os.ReadDir(modulesRoot)
	if err != nil {
		t.Fatalf("read internal/modules: %v", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, ok := moduleLayers[e.Name()]; !ok {
			t.Errorf("module %q is missing from moduleLayers in arch_test.go; declare its DAG layer explicitly", e.Name())
		}
	}

	fset := token.NewFileSet()
	adaptersAST, err := parser.ParseFile(fset, "adapters.go", nil, 0)
	if err != nil {
		t.Fatalf("parse adapters.go: %v", err)
	}
	appAST, err := parser.ParseFile(fset, "app.go", nil, 0)
	if err != nil {
		t.Fatalf("parse app.go: %v", err)
	}

	edges, violations := analyzeModuleLayerDAG(adaptersAST, appAST)
	if len(edges) == 0 {
		t.Fatal("expected at least one cross-module dependency edge in internal/app")
	}
	for _, msg := range violations {
		t.Error(msg)
	}
}

func TestModuleLayerDAGDetectsViolations(t *testing.T) {
	t.Parallel()

	parse := func(t *testing.T, name, src string) *ast.File {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		return f
	}

	cases := []struct {
		name        string
		adaptersSrc string
		appSrc      string
		wantSubstr  string
	}{
		{
			name: "upward adapter edge violates DAG",
			adaptersSrc: `package app
type badAdapter struct { svc *account.Service }
var _ files.SomePort = (*badAdapter)(nil)
`,
			appSrc:     `package app`,
			wantSubstr: "layer violation (adapter:badAdapter): files (layer 1) must not depend on account (layer 2)",
		},
		{
			name: "same-layer adapter edge violates DAG",
			adaptersSrc: `package app
type peerAdapter struct { svc *access.Service }
var _ files.PeerPort = (*peerAdapter)(nil)
`,
			appSrc:     `package app`,
			wantSubstr: "layer violation (adapter:peerAdapter): files (layer 1) must not depend on access (layer 1)",
		},
		{
			name: "adapter without compile-time interface assertion is flagged",
			adaptersSrc: `package app
type uncheckedAdapter struct { svc *account.Service }
`,
			appSrc:     `package app`,
			wantSubstr: "adapter uncheckedAdapter wraps module account but has no compile-time interface assertion",
		},
		{
			name:        "direct upward ServiceDeps edge violates DAG",
			adaptersSrc: `package app`,
			appSrc: `package app
func wire() {
	accountSvc := account.NewService()
	_ = files.NewService(files.ServiceDeps{Upstream: accountSvc})
}
`,
			wantSubstr: "layer violation (direct:files.ServiceDeps): files (layer 1) must not depend on account (layer 2)",
		},
		{
			name: "secondary adapter capability edge violates DAG",
			adaptersSrc: `package app
type badAdapter struct { svc *audit.Service; svcAuth *account.Service }
var _ access.SomePort = (*badAdapter)(nil)
`,
			appSrc:     `package app`,
			wantSubstr: "layer violation (adapter:badAdapter): access (layer 1) must not depend on account (layer 2)",
		},
		{
			name:        "module capability accessor in ServiceDeps violates DAG",
			adaptersSrc: `package app`,
			appSrc: `package app
func wire() {
	accessSvc := access.NewService()
	_ = files.NewService(files.ServiceDeps{Upstream: accessSvc.Authorization()})
}
`,
			wantSubstr: "layer violation (direct:files.ServiceDeps): files (layer 1) must not depend on access (layer 1)",
		},
		{
			name:        "inline adapter literal in ServiceDeps violates DAG",
			adaptersSrc: `package app`,
			appSrc: `package app
func wire() {
	accountSvc := account.NewService()
	_ = files.NewService(files.ServiceDeps{Upstream: &inlineAdapter{svc: accountSvc}})
}
`,
			wantSubstr: "layer violation (direct:files.ServiceDeps): files (layer 1) must not depend on account (layer 2)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, violations := analyzeModuleLayerDAG(parse(t, "adapters.go", tc.adaptersSrc), parse(t, "app.go", tc.appSrc))
			for _, v := range violations {
				if strings.Contains(v, tc.wantSubstr) {
					return
				}
			}
			t.Fatalf("violations = %v, want substring %q", violations, tc.wantSubstr)
		})
	}
}

type moduleEdge struct {
	consumer string
	provider string
	source   string
}

func analyzeModuleLayerDAG(adaptersAST, appAST *ast.File) ([]moduleEdge, []string) {
	edges, violations := collectAdapterEdges(adaptersAST)
	edges = append(edges, collectDirectServiceDepsEdges(appAST)...)

	for _, edge := range edges {
		consumerLayer, okC := moduleLayers[edge.consumer]
		providerLayer, okP := moduleLayers[edge.provider]
		if !okC {
			violations = append(violations, "unknown consumer module "+edge.consumer+" in edge "+edge.consumer+" -> "+edge.provider+" ("+edge.source+")")
			continue
		}
		if !okP {
			violations = append(violations, "unknown provider module "+edge.provider+" in edge "+edge.consumer+" -> "+edge.provider+" ("+edge.source+")")
			continue
		}
		if consumerLayer <= providerLayer {
			violations = append(violations,
				"layer violation ("+edge.source+"): "+edge.consumer+" (layer "+strconv.Itoa(consumerLayer)+") must not depend on "+edge.provider+" (layer "+strconv.Itoa(providerLayer)+"); dependencies must flow strictly downward",
			)
		}
	}
	return edges, violations
}

// collectAdapterEdges extracts consumer -> provider edges from adapter structs and compile-time assertions in adapters.go.
func collectAdapterEdges(fileAST *ast.File) ([]moduleEdge, []string) {
	adapterProviders := make(map[string][]string)
	for _, decl := range fileAST.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			for _, field := range st.Fields.List {
				for _, name := range field.Names {
					if !isAdapterServiceField(name.Name) {
						continue
					}
					if pkg := extractPackageName(field.Type); pkg != "" {
						providers := adapterProviders[ts.Name.Name]
						if !slices.Contains(providers, pkg) {
							adapterProviders[ts.Name.Name] = append(providers, pkg)
						}
					}
				}
			}
		}
	}

	var (
		edges      []moduleEdge
		violations []string
		asserted   = make(map[string]bool)
	)
	for _, decl := range fileAST.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || vs.Type == nil || len(vs.Values) != 1 {
				continue
			}
			consumerPkg := extractPackageName(vs.Type)
			adapterType := extractAdapterTypeName(vs.Values[0])
			if consumerPkg == "" || adapterType == "" {
				continue
			}
			providers := adapterProviders[adapterType]
			if len(providers) == 0 {
				violations = append(violations, "adapter "+adapterType+" implements "+consumerPkg+" interface but has no service field referencing a module")
				continue
			}
			asserted[adapterType] = true
			for _, providerPkg := range providers {
				edges = append(edges, moduleEdge{
					consumer: consumerPkg,
					provider: providerPkg,
					source:   "adapter:" + adapterType,
				})
			}
		}
	}
	for adapterType, providers := range adapterProviders {
		if !asserted[adapterType] {
			violations = append(violations, "adapter "+adapterType+" wraps module "+strings.Join(providers, ", ")+" but has no compile-time interface assertion (var _ <consumer>.<Interface> = (*"+adapterType+")(nil))")
		}
	}
	return edges, violations
}

// collectDirectServiceDepsEdges extracts direct module -> module dependencies (and inline adapter
// composite literals referencing module services) passed into <mod>.ServiceDeps{} in app.go.
func collectDirectServiceDepsEdges(fileAST *ast.File) []moduleEdge {
	varModule := make(map[string]string)
	ast.Inspect(fileAST, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) == 0 || len(assign.Rhs) != 1 {
			return true
		}
		lhsIdent, ok := assign.Lhs[0].(*ast.Ident)
		if !ok {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if pkgIdent, ok := sel.X.(*ast.Ident); ok {
				if _, isMod := moduleLayers[pkgIdent.Name]; isMod {
					varModule[lhsIdent.Name] = pkgIdent.Name
				}
			}
		}
		return true
	})

	var edges []moduleEdge
	ast.Inspect(fileAST, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ServiceDeps" {
			return true
		}
		consumerPkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if _, isMod := moduleLayers[consumerPkg.Name]; !isMod {
			return true
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			for _, providerPkg := range extractReferencedModuleVars(kv.Value, varModule) {
				if providerPkg != consumerPkg.Name {
					edges = append(edges, moduleEdge{
						consumer: consumerPkg.Name,
						provider: providerPkg,
						source:   "direct:" + consumerPkg.Name + ".ServiceDeps",
					})
				}
			}
		}
		return true
	})
	return edges
}

func extractReferencedModuleVars(expr ast.Expr, varModule map[string]string) []string {
	switch v := expr.(type) {
	case *ast.Ident:
		if mod, ok := varModule[v.Name]; ok {
			return []string{mod}
		}
	case *ast.SelectorExpr:
		return extractReferencedModuleVars(v.X, varModule)
	case *ast.CallExpr:
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			return extractReferencedModuleVars(sel.X, varModule)
		}
	case *ast.UnaryExpr:
		return extractReferencedModuleVars(v.X, varModule)
	case *ast.CompositeLit:
		var mods []string
		for _, elt := range v.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				mods = append(mods, extractReferencedModuleVars(kv.Value, varModule)...)
			}
		}
		return mods
	}
	return nil
}

func extractPackageName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return extractPackageName(t.X)
	case *ast.SelectorExpr:
		if ident, ok := t.X.(*ast.Ident); ok {
			return ident.Name
		}
	}
	return ""
}

func extractAdapterTypeName(expr ast.Expr) string {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return ""
	}
	fn := ast.Unparen(call.Fun)
	if star, ok := fn.(*ast.StarExpr); ok {
		if ident, ok := star.X.(*ast.Ident); ok {
			return ident.Name
		}
	}
	return ""
}

func isAdapterServiceField(name string) bool {
	return name == "svc" || (strings.HasPrefix(name, "svc") && len(name) > 3 && name[3] >= 'A' && name[3] <= 'Z')
}

// findAdapterBackfills reports assignments to adapter service fields after construction.
func findAdapterBackfills(fset *token.FileSet, fileAST *ast.File) []token.Position {
	var out []token.Position
	ast.Inspect(fileAST, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			if sel, ok := lhs.(*ast.SelectorExpr); ok && isAdapterServiceField(sel.Sel.Name) {
				out = append(out, fset.Position(assign.Pos()))
			}
		}
		return true
	})
	return out
}
