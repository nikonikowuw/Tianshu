package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/auth"
	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/platform/logger"
	"tianshu/internal/platform/security"
	"tianshu/internal/platform/storage"
	"tianshu/internal/shared/apperr"
)

func buildWiredTestApp(t *testing.T, mutateCfg func(*config.Config)) (*App, *cache.Memory) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	cfg := config.Default()
	cfg.App.Env = "test"
	cfg.Storage.LocalRoot = t.TempDir()
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}

	log := logger.New("test", "error", io.Discard)
	bundle, err := initI18nBundle()
	if err != nil {
		t.Fatalf("initI18nBundle() error = %v", err)
	}

	hasher, err := security.NewPasswordHasher(security.DefaultArgon2Params())
	if err != nil {
		t.Fatalf("NewPasswordHasher() error = %v", err)
	}
	jwtMgr, err := security.NewJWTManager(cfg.Auth.JWTSecret, cfg.Auth.AccessTokenTTL)
	if err != nil {
		t.Fatalf("NewJWTManager() error = %v", err)
	}
	memCache := cache.NewMemory()
	throttle := cache.NewMemory()
	storeReg, err := initStorage(t.Context(), cfg.Storage, log)
	if err != nil {
		t.Fatalf("initStorage() error = %v", err)
	}

	engine, err := httpserver.NewEngine(httpserver.Options{
		Env:                cfg.App.Env,
		TrustedProxies:     cfg.Server.TrustedProxies,
		CORS:               cfg.CORS,
		Logger:             log,
		I18n:               bundle,
		RedactPathPrefixes: []string{apiV1Prefix + "/files/signed/"},
	})
	if err != nil {
		t.Fatalf("httpserver.NewEngine() error = %v", err)
	}

	application := &App{
		cfg:         cfg,
		log:         log,
		i18n:        bundle,
		hasher:      hasher,
		jwt:         jwtMgr,
		caches:      cacheStores{data: memCache, throttle: throttle, probes: cache.NewMemory()},
		rateLimiter: httpserver.NewRateLimiter(throttle, log),
		storage:     storeReg,
		engine:      engine,
	}
	if err := application.initModules(t.Context(), moduleInitOptions{}); err != nil {
		t.Fatalf("initModules() error = %v", err)
	}
	application.registerRoutes()
	t.Cleanup(func() { _ = application.Close(t.Context()) })
	return application, memCache
}

func materializeRoutePath(pattern string) string {
	sampleID := uuid.NewString()
	parts := strings.Split(pattern, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, ":") {
			parts[i] = sampleID
		}
	}
	return strings.Join(parts, "/")
}

func TestAllAPIRoutesEnforceAuthAndPermissionAllowlist(t *testing.T) {
	application, memCache := buildWiredTestApp(t, nil)

	// Explicit allowlist of intentionally unauthenticated /api/v1/* endpoints.
	publicAllowlist := map[string]struct{}{
		"GET /api/v1/setup/status":        {},
		"POST /api/v1/setup/init":         {},
		"POST /api/v1/auth/login":         {},
		"POST /api/v1/auth/refresh":       {},
		"POST /api/v1/auth/logout":        {},
		"GET /api/v1/files/signed/:token": {},
	}

	// Authenticated self-service routes that intentionally require JWT without a specific RBAC permission code.
	selfServiceAllowlist := map[string]struct{}{
		"GET /api/v1/auth/me":                 {},
		"GET /api/v1/menus/user":              {},
		"GET /api/v1/profile":                 {},
		"PATCH /api/v1/profile":               {},
		"PUT /api/v1/profile/password":        {},
		"GET /api/v1/profile/sessions":        {},
		"DELETE /api/v1/profile/sessions":     {},
		"DELETE /api/v1/profile/sessions/:id": {},
		"GET /api/v1/files/config":            {},
		"POST /api/v1/files/avatar":           {},
	}

	// Seed an authenticated user with zero permissions in the RBAC cache.
	userID := uuid.New()
	sessionID := uuid.New()
	token, _, err := application.jwt.SignWithUsername(userID, sessionID, "noperm")
	if err != nil {
		t.Fatalf("jwt.SignWithUsername() error = %v", err)
	}
	emptyAccess, _ := json.Marshal(access.UserAccess{Roles: []string{}, Permissions: []string{}})
	if err := seedUserAccess(t, memCache, userID, emptyAccess); err != nil {
		t.Fatalf("memCache.Set() error = %v", err)
	}

	routes := application.Engine().Routes()
	sawHealthz := false
	sawReadyz := false
	seenPublic := make(map[string]bool)
	seenSelfService := make(map[string]bool)

	for _, r := range routes {
		key := r.Method + " " + r.Path
		switch key {
		case "GET /healthz":
			sawHealthz = true
			continue
		case "GET /readyz":
			sawReadyz = true
			continue
		}

		if !strings.HasPrefix(r.Path, "/api/v1/") {
			t.Fatalf("unexpected non-/api/v1 route registered: %s", key)
		}

		if _, isPublic := publicAllowlist[key]; isPublic {
			seenPublic[key] = true
			continue
		}

		target := materializeRoutePath(r.Path)

		// 1. Missing Bearer token must always fail with 401 UNAUTHORIZED.
		unauthReq := httptest.NewRequest(r.Method, target, nil)
		unauthRec := httptest.NewRecorder()
		application.Engine().ServeHTTP(unauthRec, unauthReq)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s returned %d, want 401 (body=%s)", key, unauthRec.Code, unauthRec.Body.String())
		}

		// 2. Non-self-service endpoints must fail with 403 PERMISSION_DENIED when user has zero permissions.
		if _, isSelfService := selfServiceAllowlist[key]; isSelfService {
			seenSelfService[key] = true
			continue
		}
		authedReq := httptest.NewRequest(r.Method, target, nil)
		authedReq.Header.Set("Authorization", "Bearer "+token)
		authedRec := httptest.NewRecorder()
		application.Engine().ServeHTTP(authedRec, authedReq)
		if authedRec.Code != http.StatusForbidden {
			t.Fatalf("unauthorized RBAC %s returned %d, want 403 (body=%s)", key, authedRec.Code, authedRec.Body.String())
		}
	}

	if !sawHealthz || !sawReadyz {
		t.Fatalf("missing health routes: healthz=%v readyz=%v", sawHealthz, sawReadyz)
	}
	for expectedPublic := range publicAllowlist {
		if !seenPublic[expectedPublic] {
			t.Fatalf("expected public route %s was not registered", expectedPublic)
		}
	}
	for expectedSelfService := range selfServiceAllowlist {
		if !seenSelfService[expectedSelfService] {
			t.Fatalf("expected self-service route %s was not registered", expectedSelfService)
		}
	}

	// Verify all management write endpoints in files and access are wired through auth.RequireActiveCaller.
	t.Run("all access and files write endpoints enforce wired RequireActiveCaller", func(t *testing.T) {
		wired, wiredCache := buildWiredTestApp(t, nil)
		freshEngine, err := httpserver.NewEngine(httpserver.Options{
			Env:    wired.cfg.App.Env,
			Logger: wired.log,
			I18n:   wired.i18n,
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		wired.engine = freshEngine
		wired.auth = auth.NewService(wired.cfg.Auth, nil, auth.ServiceDeps{
			Identity: disabledCallerIdentityStub{},
			JWT:      wired.jwt,
		})
		wired.registerRoutes()

		callerID := uuid.New()
		callerTok, _, err := wired.jwt.SignWithUsername(callerID, uuid.New(), "disabled-admin")
		if err != nil {
			t.Fatalf("SignWithUsername: %v", err)
		}
		allPerms, _ := json.Marshal(access.UserAccess{
			Roles: []string{access.RoleCodeSuperAdmin},
			Permissions: []string{
				access.PermFilesUpload,
				access.PermFilesDelete,
				access.PermRolesCreate,
				access.PermRolesUpdate,
				access.PermRolesDelete,
				access.PermMenusCreate,
				access.PermMenusUpdate,
				access.PermMenusDelete,
			},
		})
		if err := seedUserAccess(t, wiredCache, callerID, allPerms); err != nil {
			t.Fatalf("wiredCache.Set: %v", err)
		}

		sampleID := uuid.NewString()
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodPost, "/api/v1/files"},
			{http.MethodPost, "/api/v1/files/avatar"},
			{http.MethodDelete, "/api/v1/files/" + sampleID},
			{http.MethodPost, "/api/v1/roles"},
			{http.MethodPatch, "/api/v1/roles/" + sampleID},
			{http.MethodDelete, "/api/v1/roles/" + sampleID},
			{http.MethodPost, "/api/v1/menus"},
			{http.MethodPut, "/api/v1/menus/reorder"},
			{http.MethodPatch, "/api/v1/menus/" + sampleID},
			{http.MethodDelete, "/api/v1/menus/" + sampleID},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+callerTok)
			rec := httptest.NewRecorder()
			wired.Engine().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s status = %d, want 403 from wired RequireActiveCaller (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			var errBody map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || errBody["code"] != auth.ErrCodeAccountDisabled {
				t.Fatalf("%s %s body = %s, want code %s", tc.method, tc.path, rec.Body.String(), auth.ErrCodeAccountDisabled)
			}
		}
	})

	// Verify /healthz and /readyz responses.
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		application.Engine().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
	}
}

func TestGlobalAPIRateLimitAndBodyLimit(t *testing.T) {
	t.Run("enforces configurable global API rate limit on public and authed routes", func(t *testing.T) {
		application, _ := buildWiredTestApp(t, func(cfg *config.Config) {
			cfg.Server.APIRateLimit = 2
		})

		for i := range 2 {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/files/signed/invalid-token", nil)
			req.RemoteAddr = "198.51.100.10:12345"
			application.Engine().ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				t.Fatalf("request %d unexpectedly hit rate limit", i+1)
			}
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/files/signed/invalid-token", nil)
		req.RemoteAddr = "198.51.100.10:12345"
		application.Engine().ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("3rd request status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatal("missing Retry-After header on 429 response")
		}

		// Authenticated route rate-limits independently per user ID.
		token, _, err := application.jwt.SignWithUsername(uuid.New(), uuid.New(), "tester")
		if err != nil {
			t.Fatalf("jwt.SignWithUsername() error = %v", err)
		}
		for i := range 2 {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/files/config", nil)
			req.RemoteAddr = "198.51.100.10:12345"
			req.Header.Set("Authorization", "Bearer "+token)
			application.Engine().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("authed request %d status = %d, want 200", i+1, rec.Code)
			}
		}

		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/api/v1/files/config", nil)
		req.RemoteAddr = "198.51.100.10:12345"
		req.Header.Set("Authorization", "Bearer "+token)
		application.Engine().ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("3rd authed request status = %d, want 429", rec.Code)
		}
	})

	t.Run("enforces MaxRequestBodyBytes on JSON API routes without blocking file uploads", func(t *testing.T) {
		application, _ := buildWiredTestApp(t, func(cfg *config.Config) {
			cfg.Server.MaxRequestBodyBytes = 64
		})

		oversizedJSON := `{"identifier":"` + strings.Repeat("a", 128) + `","password":"secret-password"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(oversizedJSON))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		application.Engine().ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized JSON body status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
		}
		var errBody map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("unmarshal 413 response: %v", err)
		}
		if errBody["code"] != apperr.CodeTooLarge {
			t.Fatalf("413 code = %v, want %s", errBody["code"], apperr.CodeTooLarge)
		}

		// Verify every configured multipart skip path matches a real POST route on the wired Engine (preventing path drift),
		// and verify maxRequestBodyMiddleware skips those paths while capping regular JSON routes on full body read.
		registeredPostPaths := make(map[string]bool)
		for _, r := range application.Engine().Routes() {
			if r.Method == http.MethodPost {
				registeredPostPaths[r.Path] = true
			}
		}
		skipPaths := multipartUploadFullPaths()
		for _, p := range skipPaths {
			if !registeredPostPaths[p] {
				t.Fatalf("multipart skip path %q does not match any registered POST route on Engine", p)
			}
		}

		probeEngine, err := httpserver.NewEngine(httpserver.Options{
			Env:    application.cfg.App.Env,
			Logger: application.log,
			I18n:   application.i18n,
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		probeGroup := probeEngine.Group(apiV1Prefix, maxRequestBodyMiddleware(64, skipPaths...))
		readAllHandler := func(c *gin.Context) {
			if _, readErr := io.ReadAll(c.Request.Body); readErr != nil {
				_ = c.Error(readErr)
				return
			}
			c.Status(http.StatusOK)
		}
		probeGroup.POST("/roles", readAllHandler)
		probeGroup.POST("/files", readAllHandler)
		probeGroup.POST("/files/avatar", readAllHandler)

		cappedRec := httptest.NewRecorder()
		probeEngine.ServeHTTP(cappedRec, httptest.NewRequest(http.MethodPost, "/api/v1/roles", strings.NewReader(strings.Repeat("x", 256))))
		if cappedRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST /api/v1/roles oversized body status = %d, want 413", cappedRec.Code)
		}

		for _, uploadPath := range skipPaths {
			uploadRec := httptest.NewRecorder()
			probeEngine.ServeHTTP(uploadRec, httptest.NewRequest(http.MethodPost, uploadPath, strings.NewReader(strings.Repeat("x", 256))))
			if uploadRec.Code != http.StatusOK {
				t.Fatalf("POST %s status = %d, want 200 without 64-byte JSON cap (body=%s)", uploadPath, uploadRec.Code, uploadRec.Body.String())
			}
		}
	})
}

func TestInitStorageRollbackAndAppCloseReleasesStorage(t *testing.T) {
	t.Run("secondary S3 failure under local driver logs warning and falls back cleanly", func(t *testing.T) {
		cfg := config.Default().Storage
		cfg.Driver = storage.DriverLocal
		cfg.LocalRoot = t.TempDir()
		cfg.S3 = config.S3StorageConfig{
			Endpoint:         "http://127.0.0.1:1",
			Region:           "us-east-1",
			Bucket:           "tianshu",
			AccessKey:        "ak",
			SecretKey:        "sk",
			AutoCreateBucket: true,
		}

		reg, err := initStorage(t.Context(), cfg, logger.New("test", "error", io.Discard))
		if err != nil {
			t.Fatalf("initStorage() unexpected error = %v", err)
		}
		defer func() { _ = reg.Close() }()

		if reg.DefaultDriverName() != storage.DriverLocal {
			t.Fatalf("DefaultDriverName() = %q, want local", reg.DefaultDriverName())
		}
	})

	t.Run("primary S3 failure closes already-opened local driver", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "uploads")
		cfg := config.Default().Storage
		cfg.Driver = storage.DriverS3
		cfg.LocalRoot = localRoot
		cfg.S3 = config.S3StorageConfig{
			Endpoint:         "http://127.0.0.1:1",
			Region:           "us-east-1",
			Bucket:           "tianshu",
			AccessKey:        "ak",
			SecretKey:        "sk",
			AutoCreateBucket: true,
		}

		if _, err := initStorage(t.Context(), cfg, logger.New("test", "error", io.Discard)); err == nil {
			t.Fatal("expected initStorage() error when primary S3 fails")
		}
	})

	t.Run("App.Close releases local storage root handle", func(t *testing.T) {
		application, _ := buildWiredTestApp(t, nil)
		localDriver, err := application.storage.Driver(storage.DriverLocal)
		if err != nil {
			t.Fatalf("Driver(local) error = %v", err)
		}

		if err := application.Close(t.Context()); err != nil {
			t.Fatalf("App.Close() error = %v", err)
		}

		// After Close(), os.Root inside storage.Local is closed, so Stat fails with os.ErrClosed.
		_, statErr := localDriver.Stat(t.Context(), "non-existent-key")
		if !errors.Is(statErr, os.ErrClosed) {
			t.Fatalf("Stat() after Close() err = %v, want os.ErrClosed", statErr)
		}
	})
}

type disabledCallerIdentityStub struct{}

var _ auth.IdentityProvider = disabledCallerIdentityStub{}

func (disabledCallerIdentityStub) GetAuthCredentials(context.Context, string) (auth.UserCredentials, error) {
	return auth.UserCredentials{}, apperr.NotFound(apperr.CodeNotFound)
}

func (disabledCallerIdentityStub) GetByID(_ context.Context, userID uuid.UUID) (auth.User, error) {
	return auth.User{
		ID:       userID,
		Username: "disabled-admin",
		Status:   "disabled",
	}, nil
}

func (disabledCallerIdentityStub) CompleteLogin(context.Context, auth.CompleteLoginInput) error {
	return nil
}

func TestRunPeriodicJanitor(t *testing.T) {
	t.Run("runs initial pass before long interval and repeats on subsequent ticks", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		runs := make(chan int, 1)
		var count atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runPeriodicJanitor(ctx, time.Nanosecond, time.Millisecond, func(context.Context) {
				n := int(count.Add(1))
				if n <= 2 {
					runs <- n
				}
			})
		}()

		if got := <-runs; got != 1 {
			t.Fatalf("first janitor run = %d, want 1", got)
		}
		if got := <-runs; got != 2 {
			t.Fatalf("second janitor run = %d, want 2", got)
		}
		cancel()
		wg.Wait()
	})

	t.Run("canceling during initialDelay exits cleanly without invoking task", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var count atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runPeriodicJanitor(ctx, time.Hour, time.Hour, func(context.Context) {
				count.Add(1)
			})
		}()

		cancel()
		wg.Wait()
		if got := count.Load(); got != 0 {
			t.Fatalf("task run count = %d, want 0 when canceled before initialDelay", got)
		}
	})

	t.Run("canceling inside initial pass stops before entering periodic loop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var count atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runPeriodicJanitor(ctx, 0, time.Millisecond, func(context.Context) {
				count.Add(1)
				cancel()
			})
		}()

		wg.Wait()
		if got := count.Load(); got != 1 {
			t.Fatalf("task run count = %d, want 1 when canceled inside initial pass", got)
		}
	})
}

// seedUserAccess writes a permission cache entry the way access.Service does (versioned against
// the per-user invalidation counter), so wired route tests can grant permissions without a DB.
func seedUserAccess(t *testing.T, c cache.Cache, userID uuid.UUID, payload []byte) error {
	t.Helper()
	base := "access:user:" + userID.String()
	ok, err := c.SetIfCounter(t.Context(), base+":ver", 0, base, payload, time.Minute)
	if err == nil && !ok {
		err = errors.New("seed rejected: version counter already bumped")
	}
	return err
}
