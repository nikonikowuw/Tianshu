package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/knadh/koanf/parsers/toml/v2"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

const (
	defaultDevJWTSecret   = "dev-only-change-me-at-least-32-bytes-secret"
	defaultDevDatabaseDSN = "postgres://tianshu:tianshu@localhost:5432/tianshu?sslmode=disable"
	minJWTSecretLength    = 32
)

// DefaultPaths lists candidate TOML config files loaded in ascending precedence when no explicit path is provided.
var DefaultPaths = []string{
	"configs/config.toml",
	"config.toml",
	"configs/config.local.toml",
	"config.local.toml",
}

// Config holds all runtime configuration loaded from TOML and TIANSHU_* environment variables.
type Config struct {
	App       AppConfig       `koanf:"app"`
	Server    ServerConfig    `koanf:"server"`
	CORS      CORSConfig      `koanf:"cors"`
	Database  DatabaseConfig  `koanf:"database"`
	Cache     CacheConfig     `koanf:"cache"`
	Storage   StorageConfig   `koanf:"storage"`
	Auth      AuthConfig      `koanf:"auth"`
	Bootstrap BootstrapConfig `koanf:"bootstrap"`
	Audit     AuditConfig     `koanf:"audit"`
	Log       LogConfig       `koanf:"log"`
}

// AppConfig defines application environment metadata.
type AppConfig struct {
	Env  string `koanf:"env"`
	Name string `koanf:"name"`
}

// ServerConfig defines HTTP server timeouts, limits, and proxy trust boundaries.
type ServerConfig struct {
	Addr                    string        `koanf:"addr"`
	ReadTimeout             time.Duration `koanf:"read_timeout"`
	WriteTimeout            time.Duration `koanf:"write_timeout"`
	IdleTimeout             time.Duration `koanf:"idle_timeout"`
	ShutdownTimeout         time.Duration `koanf:"shutdown_timeout"`
	TrustedProxies          []string      `koanf:"trusted_proxies"`
	APIRateLimit            int           `koanf:"api_rate_limit"`
	SetupRateLimit          int           `koanf:"setup_rate_limit"`
	PasswordChangeRateLimit int           `koanf:"password_change_rate_limit"`
	MaxRequestBodyBytes     int64         `koanf:"max_request_body_bytes"`
}

// CORSConfig configures optional explicit cross-origin access.
type CORSConfig struct {
	Enabled        bool     `koanf:"enabled"`
	AllowedOrigins []string `koanf:"allowed_origins"`
}

// DatabaseConfig defines PostgreSQL pool and auto-migration settings.
type DatabaseConfig struct {
	DSN             string        `koanf:"dsn"`
	AutoMigrate     bool          `koanf:"auto_migrate"`
	MaxConns        int32         `koanf:"max_conns"`
	MinConns        int32         `koanf:"min_conns"`
	MaxConnLifetime time.Duration `koanf:"max_conn_lifetime"`
}

// CacheConfig selects the cross-request state store (permission cache, rate limits, login cooldown).
// "memory" (default) keeps a single instance free of external dependencies; "redis" shares that state
// so multiple instances can run behind a load balancer. Switching needs no code changes, e.g.
// TIANSHU_CACHE__DRIVER=redis TIANSHU_CACHE__REDIS_ADDR=redis:6379.
type CacheConfig struct {
	Driver         string `koanf:"driver"`
	RedisAddr      string `koanf:"redis_addr"`
	RedisUsername  string `koanf:"redis_username"`
	RedisPassword  string `koanf:"redis_password"`
	RedisDB        int    `koanf:"redis_db"`
	RedisKeyPrefix string `koanf:"redis_key_prefix"`
	RedisTLS       bool   `koanf:"redis_tls"`
}

// StorageConfig defines object storage driver, size limits, MIME extensions, and S3 settings.
type StorageConfig struct {
	Driver             string          `koanf:"driver"`
	LocalRoot          string          `koanf:"local_root"`
	MaxFileSizeBytes   int64           `koanf:"max_file_size_bytes"`
	MaxAvatarSizeBytes int64           `koanf:"max_avatar_size_bytes"`
	UploadRateLimit    int             `koanf:"upload_rate_limit"`
	AllowedMIMETypes   []string        `koanf:"allowed_mime_types"`
	SignedURLTTL       time.Duration   `koanf:"signed_url_ttl"`
	SignedURLSecret    string          `koanf:"signed_url_secret"`
	S3                 S3StorageConfig `koanf:"s3"`
}

// S3StorageConfig configures an AWS S3 or S3-compatible (e.g. MinIO) object storage backend.
type S3StorageConfig struct {
	Endpoint         string `koanf:"endpoint"`
	Region           string `koanf:"region"`
	Bucket           string `koanf:"bucket"`
	AccessKey        string `koanf:"access_key"`
	SecretKey        string `koanf:"secret_key"`
	UsePathStyle     bool   `koanf:"use_path_style"`
	AutoCreateBucket bool   `koanf:"auto_create_bucket"`
}

// Configured reports whether the minimum S3 backend credentials and bucket are populated.
func (s S3StorageConfig) Configured() bool {
	return strings.TrimSpace(s.Bucket) != "" &&
		strings.TrimSpace(s.AccessKey) != "" &&
		strings.TrimSpace(s.SecretKey) != ""
}

// AuthConfig defines JWT, refresh token, endpoint rate limits, and expired session retention parameters.
type AuthConfig struct {
	JWTSecret            string        `koanf:"jwt_secret"`
	AccessTokenTTL       time.Duration `koanf:"access_token_ttl"`
	RefreshTokenTTL      time.Duration `koanf:"refresh_token_ttl"`
	CookieSecure         bool          `koanf:"cookie_secure"`
	LoginRateLimit       int           `koanf:"login_rate_limit"`
	RefreshRateLimit     int           `koanf:"refresh_rate_limit"`
	LogoutRateLimit      int           `koanf:"logout_rate_limit"`
	SessionRetentionDays int           `koanf:"session_retention_days"`
}

// BootstrapConfig configures optional unattended initial super-admin creation via environment variables.
// When Username, Email, and Password are all set on an uninitialized database, the server seeds the
// initial super administrator automatically on startup and bypasses the web /setup wizard.
type BootstrapConfig struct {
	AdminUsername    string `koanf:"admin_username"`
	AdminEmail       string `koanf:"admin_email"`
	AdminDisplayName string `koanf:"admin_display_name"`
	AdminPassword    string `koanf:"admin_password"`
}

// Enabled reports whether unattended initial administrator bootstrap credentials are fully configured.
func (b BootstrapConfig) Enabled() bool {
	return strings.TrimSpace(b.AdminUsername) != "" &&
		strings.TrimSpace(b.AdminEmail) != "" &&
		b.AdminPassword != ""
}

// AuditConfig defines audit log retention policy.
type AuditConfig struct {
	RetentionDays int `koanf:"retention_days"`
}

// LogConfig defines structured logging verbosity.
type LogConfig struct {
	Level string `koanf:"level"`
}

// Default returns a baseline configuration suitable for local development.
func Default() Config {
	return Config{
		App: AppConfig{
			Env:  "development",
			Name: "tianshu",
		},
		Server: ServerConfig{
			Addr:                    ":8080",
			ReadTimeout:             15 * time.Second,
			WriteTimeout:            30 * time.Second,
			IdleTimeout:             60 * time.Second,
			ShutdownTimeout:         10 * time.Second,
			APIRateLimit:            300,
			SetupRateLimit:          5,
			PasswordChangeRateLimit: 5,
			MaxRequestBodyBytes:     1 << 20,
		},
		Database: DatabaseConfig{
			DSN:             defaultDevDatabaseDSN,
			AutoMigrate:     true,
			MaxConns:        25,
			MinConns:        2,
			MaxConnLifetime: 30 * time.Minute,
		},
		Cache: CacheConfig{
			Driver:         "memory",
			RedisAddr:      "localhost:6379",
			RedisKeyPrefix: "tianshu:",
		},
		Storage: StorageConfig{
			Driver:             "local",
			LocalRoot:          "./data/uploads",
			MaxFileSizeBytes:   10 << 20,
			MaxAvatarSizeBytes: 2 << 20,
			UploadRateLimit:    20,
			SignedURLTTL:       5 * time.Minute,
			S3: S3StorageConfig{
				Region:       "us-east-1",
				UsePathStyle: true,
			},
		},
		Auth: AuthConfig{
			JWTSecret:            defaultDevJWTSecret,
			AccessTokenTTL:       15 * time.Minute,
			RefreshTokenTTL:      7 * 24 * time.Hour,
			CookieSecure:         false,
			LoginRateLimit:       5,
			RefreshRateLimit:     30,
			LogoutRateLimit:      30,
			SessionRetentionDays: 7,
		},
		Audit: AuditConfig{
			RetentionDays: 180,
		},
		Log: LogConfig{
			Level: "info",
		},
	}
}

// Load reads configuration from optional candidate paths and overrides with TIANSHU_* environment variables.
func Load(paths ...string) (Config, error) {
	return LoadWithExplicit("", paths)
}

// LoadWithExplicit loads explicitPath strictly when non-empty (failing if missing);
// otherwise it loads any existing files from fallbackPaths in order, then applies TIANSHU_* overrides.
func LoadWithExplicit(explicitPath string, fallbackPaths []string) (Config, error) {
	k := koanf.New(".")

	if explicitPath != "" {
		if _, err := os.Stat(explicitPath); err != nil {
			return Config{}, fmt.Errorf("stat explicit config %s: %w", explicitPath, err)
		}
		if err := k.Load(file.Provider(explicitPath), toml.Parser()); err != nil {
			return Config{}, fmt.Errorf("load config %s: %w", explicitPath, err)
		}
	} else {
		for _, p := range fallbackPaths {
			if p == "" {
				continue
			}
			if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return Config{}, fmt.Errorf("stat config %s: %w", p, err)
			}
			if err := k.Load(file.Provider(p), toml.Parser()); err != nil {
				return Config{}, fmt.Errorf("load config %s: %w", p, err)
			}
		}
	}

	if err := k.Load(env.Provider(".", env.Opt{
		Prefix: "TIANSHU_",
		TransformFunc: func(key, val string) (string, any) {
			trimmed := strings.TrimPrefix(key, "TIANSHU_")
			normalized := strings.ToLower(strings.ReplaceAll(trimmed, "__", "."))
			return normalized, val
		},
	}), nil); err != nil {
		return Config{}, fmt.Errorf("load env config: %w", err)
	}

	cfg := Default()
	if err := k.Unmarshal("", &cfg); err != nil {
		return Config{}, fmt.Errorf("unmarshal config: %w", err)
	}

	// Support concise flat env aliases for unattended initial administrator bootstrap.
	applyEnvFallback(&cfg.Bootstrap.AdminUsername, "TIANSHU_ADMIN_USERNAME")
	applyEnvFallback(&cfg.Bootstrap.AdminEmail, "TIANSHU_ADMIN_EMAIL")
	applyEnvFallback(&cfg.Bootstrap.AdminDisplayName, "TIANSHU_ADMIN_DISPLAY_NAME")
	applyEnvFallback(&cfg.Bootstrap.AdminPassword, "TIANSHU_ADMIN_PASSWORD")

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyEnvFallback(dst *string, envKey string) {
	if *dst != "" {
		return
	}
	if v := os.Getenv(envKey); v != "" {
		*dst = v
	}
}

// IsProduction reports whether the service runs in production mode.
func (c Config) IsProduction() bool {
	return strings.EqualFold(c.App.Env, "production")
}

// Validate enforces security and operational invariants before startup.
func (c Config) Validate() error {
	switch c.App.Env {
	case "development", "production", "test":
	default:
		return fmt.Errorf("invalid app.env %q", c.App.Env)
	}

	if c.Server.Addr == "" {
		return errors.New("server.addr must not be empty")
	}
	if c.Server.APIRateLimit < 0 {
		return errors.New("server.api_rate_limit must be >= 0")
	}
	if c.Server.SetupRateLimit < 1 {
		return errors.New("server.setup_rate_limit must be >= 1")
	}
	if c.Server.PasswordChangeRateLimit < 1 {
		return errors.New("server.password_change_rate_limit must be >= 1")
	}
	if c.Server.MaxRequestBodyBytes < 0 {
		return errors.New("server.max_request_body_bytes must be >= 0")
	}

	if err := c.validateDatabase(); err != nil {
		return err
	}
	if err := c.validateCache(); err != nil {
		return err
	}

	if strings.TrimSpace(c.Auth.JWTSecret) == "" || len(c.Auth.JWTSecret) < minJWTSecretLength {
		return fmt.Errorf("auth.jwt_secret must be at least %d non-whitespace bytes", minJWTSecretLength)
	}
	if c.IsProduction() && c.Auth.JWTSecret == defaultDevJWTSecret {
		return errors.New("auth.jwt_secret must not use the default development secret in production")
	}
	// Production must mark the refresh-token cookie Secure so it never traverses plaintext HTTP.
	if c.IsProduction() && !c.Auth.CookieSecure {
		return errors.New("auth.cookie_secure must be true in production")
	}

	hasAnyBootstrap := strings.TrimSpace(c.Bootstrap.AdminUsername) != "" ||
		strings.TrimSpace(c.Bootstrap.AdminEmail) != "" ||
		c.Bootstrap.AdminPassword != ""
	if hasAnyBootstrap && !c.Bootstrap.Enabled() {
		return errors.New("bootstrap admin requires admin_username, admin_email, and admin_password together")
	}

	if c.CORS.Enabled {
		for _, origin := range c.CORS.AllowedOrigins {
			if strings.TrimSpace(origin) == "*" {
				return errors.New("cors.allowed_origins must not contain '*' when credentials are enabled")
			}
		}
	}

	if c.Auth.LoginRateLimit < 1 {
		return errors.New("auth.login_rate_limit must be >= 1")
	}
	if c.Auth.RefreshRateLimit < 1 {
		return errors.New("auth.refresh_rate_limit must be >= 1")
	}
	if c.Auth.LogoutRateLimit < 1 {
		return errors.New("auth.logout_rate_limit must be >= 1")
	}
	if c.Auth.SessionRetentionDays < 0 {
		return errors.New("auth.session_retention_days must be >= 0")
	}

	if c.Audit.RetentionDays < 0 {
		return errors.New("audit.retention_days must be >= 0")
	}

	if err := c.validateStorage(); err != nil {
		return err
	}

	return nil
}

func (c Config) validateStorage() error {
	driver := strings.ToLower(strings.TrimSpace(c.Storage.Driver))
	switch driver {
	case "", "local", "s3":
	default:
		return fmt.Errorf("invalid storage.driver %q (must be local or s3)", c.Storage.Driver)
	}

	if c.Storage.MaxFileSizeBytes <= 0 {
		return errors.New("storage.max_file_size_bytes must be > 0")
	}
	if c.Storage.MaxAvatarSizeBytes <= 0 {
		return errors.New("storage.max_avatar_size_bytes must be > 0")
	}
	if c.Storage.UploadRateLimit < 1 {
		return errors.New("storage.upload_rate_limit must be >= 1")
	}
	if c.Storage.SignedURLTTL <= 0 {
		return errors.New("storage.signed_url_ttl must be > 0")
	}
	if secret := strings.TrimSpace(c.Storage.SignedURLSecret); secret != "" {
		if len(secret) < minJWTSecretLength {
			return fmt.Errorf("storage.signed_url_secret must be at least %d bytes", minJWTSecretLength)
		}
		if c.IsProduction() && secret == defaultDevJWTSecret {
			return errors.New("storage.signed_url_secret must not use the default development secret in production")
		}
	}

	if driver == "s3" && !c.Storage.S3.Configured() {
		return errors.New("storage.s3 requires bucket, access_key, and secret_key when storage.driver is s3")
	}
	if c.IsProduction() && c.Storage.S3.Configured() && isWeakS3Credential(c.Storage.S3.AccessKey, c.Storage.S3.SecretKey) {
		return errors.New("storage.s3 must not use default development credentials in production")
	}

	return nil
}

func (c Config) validateDatabase() error {
	dsn := strings.TrimSpace(c.Database.DSN)
	if dsn == "" {
		return errors.New("database.dsn must not be empty")
	}
	connCfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("invalid database.dsn: %w", err)
	}
	if c.IsProduction() {
		if dsn == defaultDevDatabaseDSN || isWeakDBPassword(connCfg.Password) {
			return errors.New("database.dsn must configure a strong non-default password in production")
		}
	}
	return nil
}

func (c Config) validateCache() error {
	driver := strings.ToLower(strings.TrimSpace(c.Cache.Driver))
	switch driver {
	case "", "memory":
		return nil
	case "redis":
		if strings.TrimSpace(c.Cache.RedisAddr) == "" {
			return errors.New("cache.redis_addr is required when cache.driver is redis")
		}
		if c.Cache.RedisDB < 0 {
			return fmt.Errorf("cache.redis_db must be >= 0, got %d", c.Cache.RedisDB)
		}
		// Redis holds the permission cache and brute-force counters: unauthenticated write access
		// would allow privilege escalation, so production requires a strong password.
		if c.IsProduction() && isWeakDBPassword(c.Cache.RedisPassword) {
			return errors.New("cache.redis_password must be a strong non-default password in production")
		}
		return nil
	default:
		return fmt.Errorf("invalid cache.driver %q (supported: memory, redis)", c.Cache.Driver)
	}
}

func isWeakDBPassword(password string) bool {
	trimmed := strings.TrimSpace(password)
	switch strings.ToLower(trimmed) {
	case "", "tianshu", "postgres", "password", "123456", "admin", "root":
		return true
	default:
		return false
	}
}

func isWeakS3Credential(accessKey, secretKey string) bool {
	ak := strings.TrimSpace(accessKey)
	sk := strings.TrimSpace(secretKey)
	return (ak == "tianshu" && sk == "tianshu123456") ||
		(ak == "minioadmin" && sk == "minioadmin")
}
