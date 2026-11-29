package setup_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"tianshu/internal/modules/setup"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/platform/logger"
	"tianshu/internal/shared/apperr"
)

func TestSetupHTTPRoutesContract(t *testing.T) {
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatalf("NewBundle() error = %v", err)
	}
	if err := bundle.RegisterFS("setup", setup.LocalesFS, "locales"); err != nil {
		t.Fatalf("RegisterFS() error = %v", err)
	}

	engine, err := httpserver.NewEngine(httpserver.Options{
		Env:    "test",
		Logger: logger.New("test", "error", io.Discard),
		I18n:   bundle,
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}

	svc := setup.NewService(setup.ServiceDeps{
		Identity: &fakeIdentity{},
		Roles:    newFakeRoles(),
		Tx:       fakeTx{},
		Audit:    &fakeAudit{},
		Log:      logger.New("test", "error", io.Discard),
	})
	apiV1 := engine.Group("/api/v1")
	setup.NewHandler(svc).RegisterPublicRoutes(apiV1)

	// 1. GET /api/v1/setup/status returns uninitialized status.
	reqStatus := httptest.NewRequest(http.MethodGet, "/api/v1/setup/status", nil)
	recStatus := httptest.NewRecorder()
	engine.ServeHTTP(recStatus, reqStatus)
	if recStatus.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", recStatus.Code)
	}
	var st struct {
		Initialized bool `json:"initialized"`
	}
	if err := json.Unmarshal(recStatus.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status error = %v", err)
	}
	if st.Initialized {
		t.Fatal("expected initialized=false")
	}

	// 2. 7-char password returns 422 validation error.
	reqInvalid := httptest.NewRequest(http.MethodPost, "/api/v1/setup/init", strings.NewReader(`{
		"username": "admin",
		"email": "admin@example.com",
		"displayName": "Admin",
		"password": "1234567"
	}`))
	reqInvalid.Header.Set("Content-Type", "application/json")
	reqInvalid.RemoteAddr = "127.0.0.1:10001"
	recInvalid := httptest.NewRecorder()
	engine.ServeHTTP(recInvalid, reqInvalid)
	if recInvalid.Code != http.StatusUnprocessableEntity {
		t.Fatalf("short password status = %d, want 422 (body=%s)", recInvalid.Code, recInvalid.Body.String())
	}

	// 3. Valid 8-char password creates initial super admin (201) without envelope.
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/v1/setup/init", strings.NewReader(`{
		"username": "admin",
		"email": "admin@example.com",
		"displayName": "Super Admin",
		"password": "pass1234"
	}`))
	reqCreate.Header.Set("Content-Type", "application/json")
	reqCreate.RemoteAddr = "127.0.0.1:10002"
	recCreate := httptest.NewRecorder()
	engine.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("valid init status = %d, want 201 (body=%s)", recCreate.Code, recCreate.Body.String())
	}
	if !strings.Contains(recCreate.Body.String(), `"username":"admin"`) {
		t.Fatalf("unexpected init response body: %s", recCreate.Body.String())
	}

	// 4. Subsequent attempt returns 409 SETUP_ALREADY_INITIALIZED.
	reqSecond := httptest.NewRequest(http.MethodPost, "/api/v1/setup/init", strings.NewReader(`{
		"username": "admin2",
		"email": "admin2@example.com",
		"displayName": "Admin Two",
		"password": "pass1234"
	}`))
	reqSecond.Header.Set("Content-Type", "application/json")
	reqSecond.RemoteAddr = "127.0.0.1:10003"
	recSecond := httptest.NewRecorder()
	engine.ServeHTTP(recSecond, reqSecond)
	if recSecond.Code != http.StatusConflict {
		t.Fatalf("second init status = %d, want 409 (body=%s)", recSecond.Code, recSecond.Body.String())
	}
}

func TestSetupInitRateLimitConfigurable(t *testing.T) {
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatalf("NewBundle() error = %v", err)
	}
	if err := bundle.RegisterFS("setup", setup.LocalesFS, "locales"); err != nil {
		t.Fatalf("RegisterFS() error = %v", err)
	}
	engine, err := httpserver.NewEngine(httpserver.Options{
		Env:    "test",
		Logger: logger.New("test", "error", io.Discard),
		I18n:   bundle,
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}

	svc := setup.NewService(setup.ServiceDeps{
		Identity: &fakeIdentity{},
		Roles:    newFakeRoles(),
		Tx:       fakeTx{},
		Audit:    &fakeAudit{},
		Log:      logger.New("test", "error", io.Discard),
	})
	apiV1 := engine.Group("/api/v1")
	setup.NewHandler(svc, setup.HandlerOptions{InitRateLimit: 2}).RegisterPublicRoutes(apiV1)

	postInit := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/setup/init", strings.NewReader(`{
			"username": "admin",
			"email": "admin@example.com",
			"displayName": "Admin",
			"password": "short"
		}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "198.51.100.77:32000"
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	for i := range 2 {
		if rec := postInit(); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("attempt %d status = %d, want 422 (body=%s)", i+1, rec.Code, rec.Body.String())
		}
	}

	rec := postInit()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd attempt status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || errBody.Code != apperr.CodeRateLimited {
		t.Fatalf("unexpected 429 body: %s (err=%v)", rec.Body.String(), err)
	}
	retryAfter, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || retryAfter <= 0 {
		t.Fatalf("Retry-After = %q, want positive integer seconds", rec.Header().Get("Retry-After"))
	}
}
