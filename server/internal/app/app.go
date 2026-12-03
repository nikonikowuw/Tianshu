package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/audit"
	"tianshu/internal/modules/auth"
	"tianshu/internal/modules/dashboard"
	"tianshu/internal/modules/files"
	"tianshu/internal/modules/identity"
	"tianshu/internal/modules/setup"
	"tianshu/internal/platform/cache"
	"tianshu/internal/platform/config"
	"tianshu/internal/platform/database"
	"tianshu/internal/platform/httpserver"
	"tianshu/internal/platform/i18n"
	"tianshu/internal/platform/logger"
	"tianshu/internal/platform/security"
	"tianshu/internal/platform/storage"
	"tianshu/migrations"
)

// apiV1Prefix is the single source of truth for the public API version prefix.
const apiV1Prefix = "/api/v1"

// App is the single composition root wiring platform infrastructure, modules, and HTTP server.
type App struct {
	cfg              config.Config
	log              *slog.Logger
	i18n             *i18n.Bundle
	hasher           *security.PasswordHasher
	jwt              *security.JWTManager
	db               *pgxpool.Pool
	tx               *database.TxManager
	caches           cacheStores
	rateLimiter      *httpserver.RateLimiter
	storage          *storage.Registry
	access           *access.Service
	accessHandler    *access.Handler
	identity         *identity.Service
	identityHandler  *identity.Handler
	audit            *audit.Service
	auditHandler     *audit.Handler
	files            *files.Service
	filesHandler     *files.Handler
	auth             *auth.Service
	authHandler      *auth.Handler
	dashboardHandler *dashboard.Handler
	setupHandler     *setup.Handler
	engine           *gin.Engine
	server           *http.Server
}

// Options customizes App assembly (primarily for tests).
type Options struct {
	SkipDB bool
}

// New initializes all platform components, validates i18n catalogs, and wires HTTP routes.
func New(ctx context.Context, cfg config.Config, opts Options) (*App, error) {
	log := logger.New(cfg.App.Env, cfg.Log.Level, nil)

	bundle, err := initI18nBundle()
	if err != nil {
		return nil, err
	}

	hasher, err := security.NewPasswordHasher(security.DefaultArgon2Params())
	if err != nil {
		return nil, fmt.Errorf("init password hasher: %w", err)
	}
	jwtMgr, err := security.NewJWTManager(cfg.Auth.JWTSecret, cfg.Auth.AccessTokenTTL)
	if err != nil {
		return nil, fmt.Errorf("init jwt manager: %w", err)
	}

	var (
		pool *pgxpool.Pool
		tx   *database.TxManager
	)
	if !opts.SkipDB {
		pool, err = database.NewPool(ctx, cfg.Database)
		if err != nil {
			return nil, err
		}
		if cfg.Database.AutoMigrate {
			if err := database.Migrate(ctx, pool, migrations.FS); err != nil {
				pool.Close()
				return nil, err
			}
		}
		tx = database.NewTxManager(pool)
	}

	caches, err := initCache(ctx, cfg.Cache, log)
	if err != nil {
		closeInitResources(pool, cacheStores{}, nil)
		return nil, err
	}

	storeReg, err := initStorage(ctx, cfg.Storage, log)
	if err != nil {
		closeInitResources(pool, caches, nil)
		return nil, err
	}
	warnMultiInstanceTopology(cfg, log)

	engine, err := httpserver.NewEngine(httpserver.Options{
		Env:                cfg.App.Env,
		TrustedProxies:     cfg.Server.TrustedProxies,
		CORS:               cfg.CORS,
		Logger:             log,
		I18n:               bundle,
		RedactPathPrefixes: []string{apiV1Prefix + "/files/signed/"},
	})
	if err != nil {
		closeInitResources(pool, caches, storeReg)
		return nil, fmt.Errorf("init http engine: %w", err)
	}

	application := &App{
		cfg:         cfg,
		log:         log,
		i18n:        bundle,
		hasher:      hasher,
		jwt:         jwtMgr,
		db:          pool,
		tx:          tx,
		caches:      caches,
		rateLimiter: httpserver.NewRateLimiter(caches.throttle, log),
		storage:     storeReg,
		engine:      engine,
	}
	if pool != nil {
		if err := application.initModules(ctx, moduleInitOptions{
			syncAccessCatalog: true,
			bootstrapAdmin:    true,
		}); err != nil {
			closeInitResources(pool, caches, storeReg)
			return nil, err
		}
	}
	application.registerRoutes()

	application.server = &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           engine,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return application, nil
}

// Engine returns the wired Gin engine for HTTP contract tests.
func (a *App) Engine() *gin.Engine {
	return a.engine
}

type moduleInitOptions struct {
	syncAccessCatalog bool
	bootstrapAdmin    bool
}

func initI18nBundle() (*i18n.Bundle, error) {
	bundle, err := i18n.NewBundle()
	if err != nil {
		return nil, fmt.Errorf("init i18n bundle: %w", err)
	}
	if err := bundle.RegisterFS("access", access.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register access locales: %w", err)
	}
	if err := bundle.RegisterFS("identity", identity.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register identity locales: %w", err)
	}
	if err := bundle.RegisterFS("setup", setup.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register setup locales: %w", err)
	}
	if err := bundle.RegisterFS("auth", auth.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register auth locales: %w", err)
	}
	if err := bundle.RegisterFS("audit", audit.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register audit locales: %w", err)
	}
	if err := bundle.RegisterFS("files", files.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register files locales: %w", err)
	}
	if err := bundle.RegisterFS("dashboard", dashboard.LocalesFS, "locales"); err != nil {
		return nil, fmt.Errorf("register dashboard locales: %w", err)
	}
	if err := bundle.Validate(); err != nil {
		return nil, fmt.Errorf("validate i18n bundle: %w", err)
	}
	return bundle, nil
}

func (a *App) initModules(ctx context.Context, opts moduleInitOptions) error {
	auditSvc := audit.NewService(a.db)

	accessSvc := access.NewService(a.db, access.ServiceDeps{
		Tx:    a.tx,
		Cache: a.caches.data,
		I18n:  a.i18n,
		Audit: auditSvc,
		Log:   a.log,
	})
	if opts.syncAccessCatalog {
		if err := accessSvc.SyncCatalog(ctx); err != nil {
			return fmt.Errorf("sync access catalog: %w", err)
		}
	}

	// Store-only capabilities with no identity dependency are built first so the runtime
	// object graph stays acyclic: every adapter receives a non-nil dependency at construction
	// and is never backfilled (guarded by TestAppNoAdapterBackfill).
	sessionRegistry := auth.NewSessionRegistry(a.db)
	filesCfg := a.filesServiceConfig()
	avatarGateway := files.NewAvatarGateway(a.db, filesCfg)

	identitySvc := identity.NewService(a.db, a.hasher, identity.ServiceDeps{
		Tx:       a.tx,
		Roles:    &identityAccessAdapter{svc: accessSvc},
		Sessions: &identitySessionAdapter{svc: sessionRegistry},
		Files:    &identityFilesAdapter{svc: avatarGateway},
		Audit:    auditSvc,
		Log:      a.log,
	})

	setupSvc := setup.NewService(setup.ServiceDeps{
		Identity: &setupIdentityAdapter{svc: identitySvc},
		Roles:    accessSvc,
		Tx:       a.tx,
		Audit:    auditSvc,
		Log:      a.log,
	})
	if opts.bootstrapAdmin {
		if err := setupSvc.BootstrapFromEnv(ctx, a.cfg.Bootstrap); err != nil {
			return fmt.Errorf("bootstrap initial admin: %w", err)
		}
	}

	filesSvc := files.NewService(
		a.db,
		a.storage,
		filesCfg,
		files.ServiceDeps{
			Tx:        a.tx,
			Actors:    &filesActorAdapter{svc: identitySvc},
			AvatarRef: &filesAvatarRefAdapter{svc: identitySvc},
			Avatars:   avatarGateway,
			Audit:     auditSvc,
			Log:       a.log,
		},
	)

	authSvc := auth.NewService(
		a.cfg.Auth,
		a.db,
		auth.ServiceDeps{
			Identity:     &authIdentityAdapter{svc: identitySvc},
			Access:       &authAccessAdapter{svc: accessSvc},
			Sessions:     sessionRegistry,
			Hasher:       a.hasher,
			JWT:          a.jwt,
			Tx:           a.tx,
			Cache:        a.caches.throttle,
			ProbeCache:   a.caches.probes,
			Audit:        auditSvc,
			AvatarSigner: avatarGateway,
			Log:          a.log,
		},
	)

	var authAllowedOrigins []string
	if a.cfg.CORS.Enabled {
		authAllowedOrigins = a.cfg.CORS.AllowedOrigins
	}

	dashboardSvc := dashboard.NewService(a.db, dashboard.ServiceDeps{Tx: a.tx})

	a.audit = auditSvc
	a.auditHandler = audit.NewHandler(auditSvc)
	a.access = accessSvc
	a.accessHandler = access.NewHandler(accessSvc, a.i18n)
	a.identity = identitySvc
	a.identityHandler = identity.NewHandler(identitySvc, a.i18n, identity.HandlerOptions{
		PasswordChangeRateLimit: a.cfg.Server.PasswordChangeRateLimit,
		RateLimiter:             a.rateLimiter,
	})
	a.setupHandler = setup.NewHandler(setupSvc, setup.HandlerOptions{
		InitRateLimit: a.cfg.Server.SetupRateLimit,
		RateLimiter:   a.rateLimiter,
	})
	a.files = filesSvc
	a.filesHandler = files.NewHandler(filesSvc, files.HandlerOptions{RateLimiter: a.rateLimiter})
	a.auth = authSvc
	a.authHandler = auth.NewHandler(authSvc, authAllowedOrigins, apiV1Prefix+"/auth", auth.HandlerOptions{
		RateLimiter: a.rateLimiter,
	})
	a.dashboardHandler = dashboard.NewHandler(dashboardSvc)
	return nil
}

// filesServiceConfig assembles files.ServiceConfig once so files.Service and files.AvatarGateway
// always sign URLs with identical secret, TTL, and path prefix.
func (a *App) filesServiceConfig() files.ServiceConfig {
	signedURLSecret := strings.TrimSpace(a.cfg.Storage.SignedURLSecret)
	if signedURLSecret == "" {
		// Empty falls back to the JWT secret so existing deployments keep working;
		// production clusters should set a dedicated secret for independent rotation.
		signedURLSecret = a.cfg.Auth.JWTSecret
	}
	return files.ServiceConfig{
		MaxFileSizeBytes:    a.cfg.Storage.MaxFileSizeBytes,
		MaxAvatarSizeBytes:  a.cfg.Storage.MaxAvatarSizeBytes,
		UploadRateLimit:     a.cfg.Storage.UploadRateLimit,
		AllowedMIMETypes:    a.cfg.Storage.AllowedMIMETypes,
		SignedURLSecret:     signedURLSecret,
		SignedURLTTL:        a.cfg.Storage.SignedURLTTL,
		SignedURLPathPrefix: apiV1Prefix + "/files/signed/",
	}
}

// Run starts the HTTP server and blocks until ctx is canceled or a fatal serve error occurs.
func (a *App) Run(ctx context.Context) error {
	janitorCtx, janitorCancel := context.WithCancel(ctx)
	var janitorWG sync.WaitGroup
	if a.audit != nil && a.cfg.Audit.RetentionDays > 0 {
		janitorWG.Add(1)
		go func() {
			defer janitorWG.Done()
			a.runAuditRetentionJanitor(janitorCtx)
		}()
	}
	if a.files != nil {
		janitorWG.Add(1)
		go func() {
			defer janitorWG.Done()
			a.runFileOrphanJanitor(janitorCtx)
		}()
	}
	if a.auth != nil && a.cfg.Auth.SessionRetentionDays > 0 {
		janitorWG.Add(1)
		go func() {
			defer janitorWG.Done()
			a.runSessionCleanupJanitor(janitorCtx)
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		a.log.Info("http server listening", "addr", a.cfg.Server.Addr, "env", a.cfg.App.Env)
		if err := a.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var runErr error
	select {
	case err := <-errCh:
		janitorCancel()
		janitorWG.Wait()
		runErr = errors.Join(err, a.Close(context.Background()))
	case <-ctx.Done():
		shutdownTimeout := a.cfg.Server.ShutdownTimeout
		if shutdownTimeout <= 0 {
			shutdownTimeout = 10 * time.Second
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		var errs []error
		if a.server != nil {
			if err := a.server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, fmt.Errorf("shutdown http server: %w", err))
			}
		}
		janitorCancel()
		janitorWG.Wait()
		if err := a.closeResources(); err != nil {
			errs = append(errs, err)
		}
		runErr = errors.Join(errs...)
	}
	return runErr
}

func runPeriodicJanitor(
	ctx context.Context,
	initialDelay time.Duration,
	interval time.Duration,
	task func(ctx context.Context),
) {
	if ctx.Err() != nil {
		return
	}

	if initialDelay > 0 {
		timer := time.NewTimer(initialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			task(ctx)
		}
	} else {
		task(ctx)
	}

	if ctx.Err() != nil || interval <= 0 {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			task(ctx)
		}
	}
}

// Session-level advisory lock keys that elect a single runner per janitor across instances.
const (
	auditJanitorLockKey   = int64(0x7469616e73687510)
	filesJanitorLockKey   = int64(0x7469616e73687511)
	sessionJanitorLockKey = int64(0x7469616e73687512)
)

// exclusiveJanitor wraps task so each tick runs on at most one instance: the instance that wins the
// PostgreSQL advisory lock runs the batch, the others skip until the next tick.
func (a *App) exclusiveJanitor(name string, lockKey int64, task func(ctx context.Context)) func(ctx context.Context) {
	return func(ctx context.Context) {
		if a.db == nil {
			task(ctx)
			return
		}
		ran, err := database.RunExclusive(ctx, a.db, lockKey, func(lockedCtx context.Context) error {
			task(lockedCtx)
			return nil
		})
		switch {
		case err != nil && !errors.Is(err, context.Canceled):
			a.log.Warn("janitor leader election failed", "janitor", name, "error", err)
		case err == nil && !ran:
			a.log.Debug("janitor tick skipped; another instance holds the lock", "janitor", name)
		}
	}
}

func (a *App) runAuditRetentionJanitor(ctx context.Context) {
	const (
		initialDelay    = 2 * time.Minute
		janitorInterval = 24 * time.Hour
	)
	runPeriodicJanitor(ctx, initialDelay, janitorInterval, a.exclusiveJanitor("audit retention", auditJanitorLockKey, func(parentCtx context.Context) {
		purgeCtx, cancel := context.WithTimeout(parentCtx, 2*time.Minute)
		defer cancel()

		deleted, err := a.audit.PurgeExpired(purgeCtx, a.cfg.Audit.RetentionDays)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.log.Warn("audit retention cleanup failed", "error", err)
		} else if deleted > 0 {
			a.log.Info("audit retention cleanup completed", "deleted", deleted, "retention_days", a.cfg.Audit.RetentionDays)
		}
	}))
}

func (a *App) runFileOrphanJanitor(ctx context.Context) {
	const (
		initialDelay    = 30 * time.Second
		janitorInterval = 30 * time.Minute
		pendingTTL      = 15 * time.Minute
		batchLimit      = int32(100)
	)
	runPeriodicJanitor(ctx, initialDelay, janitorInterval, a.exclusiveJanitor("file orphan", filesJanitorLockKey, func(parentCtx context.Context) {
		cleanCtx, cancel := context.WithTimeout(parentCtx, 2*time.Minute)
		defer cancel()

		cleaned, err := a.files.CleanupOrphans(cleanCtx, pendingTTL, batchLimit)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.log.Warn("file orphan cleanup failed", "error", err)
		} else if cleaned > 0 {
			a.log.Info("file orphan cleanup completed", "cleaned", cleaned)
		}
	}))
}

func (a *App) runSessionCleanupJanitor(ctx context.Context) {
	const (
		initialDelay    = time.Minute
		janitorInterval = 6 * time.Hour
	)
	retention := time.Duration(a.cfg.Auth.SessionRetentionDays) * 24 * time.Hour
	runPeriodicJanitor(ctx, initialDelay, janitorInterval, a.exclusiveJanitor("session cleanup", sessionJanitorLockKey, func(parentCtx context.Context) {
		cleanCtx, cancel := context.WithTimeout(parentCtx, 2*time.Minute)
		defer cancel()

		deleted, err := a.auth.PurgeExpiredSessions(cleanCtx, retention)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.log.Warn("session cleanup failed", "error", err)
		} else if deleted > 0 {
			a.log.Info("session cleanup completed", "deleted", deleted)
		}
	}))
}

// Close gracefully drains HTTP connections and releases platform resources.
func (a *App) Close(ctx context.Context) error {
	var errs []error
	if a.server != nil {
		if err := a.server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, fmt.Errorf("shutdown http server: %w", err))
		}
	}
	if err := a.closeResources(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (a *App) closeResources() error {
	var errs []error
	if a.storage != nil {
		if err := a.storage.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close storage: %w", err))
		}
	}
	if err := a.caches.close(); err != nil {
		errs = append(errs, err)
	}
	if a.db != nil {
		a.db.Close()
	}
	return errors.Join(errs...)
}

func closeInitResources(pool *pgxpool.Pool, caches cacheStores, reg *storage.Registry) {
	if reg != nil {
		_ = reg.Close()
	}
	_ = caches.close()
	if pool != nil {
		pool.Close()
	}
}

func closeStorageDrivers(drivers []storage.Storage) {
	for _, d := range drivers {
		if closer, ok := d.(io.Closer); ok {
			_ = closer.Close()
		}
	}
}

// cacheStores groups the cross-request stores by purpose. The memory driver backs each with its own
// bounded instance so churn in one (bulk permission invalidations, identifier spraying) can never
// LRU-evict live entries of another (real-account brute-force counters); the redis driver serves all
// of them from one shared server so state spans every instance.
type cacheStores struct {
	data     cache.Cache // permission cache entries and their version counters
	throttle cache.Cache // HTTP rate limits, login cooldowns, per-account login budgets
	probes   cache.Cache // per-identifier counters for logins with unknown identifiers
}

// close releases every distinct store once.
func (s cacheStores) close() error {
	var errs []error
	seen := make(map[cache.Cache]struct{}, 3)
	for _, c := range []cache.Cache{s.probes, s.throttle, s.data} {
		if c == nil {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close cache: %w", err))
		}
	}
	return errors.Join(errs...)
}

// initCache builds the cross-request stores: in-process memory by default, Redis when
// cache.driver=redis. Startup fails fast when Redis is unreachable so a wrong address is caught at
// deploy time; runtime outages degrade instead (see routes.go).
func initCache(ctx context.Context, cfg config.CacheConfig, log *slog.Logger) (cacheStores, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Driver)) {
	case "", cache.DriverMemory:
		return cacheStores{data: cache.NewMemory(), throttle: cache.NewMemory(), probes: cache.NewMemory()}, nil
	case cache.DriverRedis:
		store, err := cache.NewRedis(ctx, cache.RedisConfig{
			Addr:      cfg.RedisAddr,
			Username:  cfg.RedisUsername,
			Password:  cfg.RedisPassword,
			DB:        cfg.RedisDB,
			KeyPrefix: cfg.RedisKeyPrefix,
			TLS:       cfg.RedisTLS,
		})
		if err != nil {
			return cacheStores{}, fmt.Errorf("init redis cache: %w", err)
		}
		if log != nil {
			log.Info("shared redis cache enabled",
				"addr", cfg.RedisAddr, "db", cfg.RedisDB, "key_prefix", cfg.RedisKeyPrefix, "tls", cfg.RedisTLS)
		}
		return cacheStores{data: store, throttle: store, probes: store}, nil
	default:
		return cacheStores{}, fmt.Errorf("unsupported cache driver %q", cfg.Driver)
	}
}

// warnMultiInstanceTopology flags configurations that would break once more than one instance runs.
func warnMultiInstanceTopology(cfg config.Config, log *slog.Logger) {
	if log == nil || !strings.EqualFold(strings.TrimSpace(cfg.Cache.Driver), cache.DriverRedis) {
		return
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Storage.Driver), storage.DriverLocal) || cfg.Storage.Driver == "" {
		log.Warn("cache.driver=redis enables multi-instance mode but storage.driver=local; " +
			"mount storage.local_root on a volume shared by every instance or switch to s3")
	}
}

func initStorage(ctx context.Context, cfg config.StorageConfig, log *slog.Logger) (*storage.Registry, error) {
	activeDriver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	if activeDriver == "" {
		activeDriver = storage.DriverLocal
	}

	var drivers []storage.Storage
	if activeDriver == storage.DriverLocal || strings.TrimSpace(cfg.LocalRoot) != "" {
		localRoot := strings.TrimSpace(cfg.LocalRoot)
		if localRoot == "" {
			localRoot = "./data/uploads"
		}
		localStore, err := storage.NewLocal(localRoot)
		if err != nil {
			if activeDriver == storage.DriverLocal {
				return nil, fmt.Errorf("init local storage: %w", err)
			}
			if log != nil {
				log.Warn("skipping secondary local storage driver registration", "local_root", localRoot, "error", err)
			}
		} else {
			drivers = append(drivers, localStore)
		}
	}

	if activeDriver == storage.DriverS3 || cfg.S3.Configured() {
		s3Store, err := storage.NewS3(ctx, storage.S3Config{
			Endpoint:         cfg.S3.Endpoint,
			Region:           cfg.S3.Region,
			Bucket:           cfg.S3.Bucket,
			AccessKey:        cfg.S3.AccessKey,
			SecretKey:        cfg.S3.SecretKey,
			UsePathStyle:     cfg.S3.UsePathStyle,
			AutoCreateBucket: cfg.S3.AutoCreateBucket,
		})
		if err != nil {
			if activeDriver == storage.DriverS3 {
				closeStorageDrivers(drivers)
				return nil, fmt.Errorf("init s3 storage: %w", err)
			}
			if log != nil {
				log.Warn("skipping secondary s3 storage driver registration", "endpoint", cfg.S3.Endpoint, "bucket", cfg.S3.Bucket, "error", err)
			}
		} else {
			drivers = append(drivers, s3Store)
		}
	}

	reg, err := storage.NewRegistry(activeDriver, drivers...)
	if err != nil {
		closeStorageDrivers(drivers)
		return nil, err
	}
	return reg, nil
}
