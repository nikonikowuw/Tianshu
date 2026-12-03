package database

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"tianshu/internal/platform/config"
)

type txCtxKey struct{}

type txState struct {
	tx        pgx.Tx
	readOnly  bool
	mu        sync.Mutex
	afterDone []func()
}

func (s *txState) addAfterCommit(fn func()) {
	s.mu.Lock()
	s.afterDone = append(s.afterDone, fn)
	s.mu.Unlock()
}

func (s *txState) runAfterCommit() {
	s.mu.Lock()
	hooks := s.afterDone
	s.afterDone = nil
	s.mu.Unlock()

	for _, fn := range hooks {
		fn()
	}
}

// DBTX matches the sqlc-generated query interface implemented by both *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// TxManager coordinates database transactions propagated through context.Context.
type TxManager struct {
	pool *pgxpool.Pool
}

// NewPool initializes a PostgreSQL connection pool and verifies connectivity.
func NewPool(ctx context.Context, cfg config.DatabaseConfig) (*pgxpool.Pool, error) {
	if cfg.DSN == "" {
		return nil, errors.New("database.dsn must not be empty")
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse database dsn: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	}
	if cfg.MinConns > 0 {
		poolCfg.MinConns = cfg.MinConns
	}
	if cfg.MaxConnLifetime > 0 {
		poolCfg.MaxConnLifetime = cfg.MaxConnLifetime
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return pool, nil
}

// NewTxManager creates a TxManager bound to pool.
func NewTxManager(pool *pgxpool.Pool) *TxManager {
	return &TxManager{pool: pool}
}

// WithinTx executes fn inside a transaction stored in ctx.
// If ctx already carries an active read-write transaction, fn reuses it without starting a nested tx.
// Calling WithinTx inside a read-only transaction (WithinReadTx) fails closed with an error.
// Callbacks registered via AfterCommit run in FIFO order only after the outermost transaction commits.
func (m *TxManager) WithinTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return m.withinTxWithOptions(ctx, pgx.TxOptions{}, true, fn)
}

// WithinReadTx executes fn inside a REPEATABLE READ READ ONLY transaction stored in ctx
// so multi-query read snapshots observe a consistent point-in-time view without acquiring row locks.
// If ctx already carries an active transaction, fn reuses it without starting a nested tx.
// Calling AfterCommit inside a read-only transaction panics to prevent silently dropped side effects.
func (m *TxManager) WithinReadTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return m.withinTxWithOptions(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	}, false, fn)
}

func (m *TxManager) withinTxWithOptions(
	ctx context.Context,
	opts pgx.TxOptions,
	runHooks bool,
	fn func(ctx context.Context) error,
) error {
	if state, ok := txStateFromContext(ctx); ok {
		if state.readOnly && opts.AccessMode != pgx.ReadOnly {
			return errors.New("cannot start read-write transaction inside a read-only transaction")
		}
		return fn(ctx)
	}
	if m == nil || m.pool == nil {
		return errors.New("tx manager pool must not be nil")
	}

	tx, err := m.pool.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rbCtx)
	}()

	state := &txState{
		tx:       tx,
		readOnly: opts.AccessMode == pgx.ReadOnly,
	}
	txCtx := context.WithValue(ctx, txCtxKey{}, state)
	if err := fn(txCtx); err != nil {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		rbErr := tx.Rollback(rbCtx)
		cancel()
		if rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			return fmt.Errorf("rollback transaction after %w: %v", err, rbErr)
		}
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	committed = true

	if runHooks {
		state.runAfterCommit()
	}
	return nil
}

// AfterCommit schedules fn to run after the active read-write transaction in ctx commits.
// If ctx has no active transaction, fn runs immediately.
// Calling AfterCommit inside a read-only transaction (WithinReadTx) panics because
// read-only transactions never run commit side-effect hooks.
func AfterCommit(ctx context.Context, fn func()) {
	if fn == nil {
		return
	}
	if state, ok := txStateFromContext(ctx); ok {
		if state.readOnly {
			panic("database.AfterCommit cannot be called inside a read-only transaction")
		}
		state.addAfterCommit(fn)
		return
	}
	fn()
}

// WithSimulatedTx runs fn with a simulated transaction context for unit tests that verify AfterCommit ordering.
// If fn returns nil, registered AfterCommit hooks run; otherwise they are discarded.
func WithSimulatedTx(ctx context.Context, fn func(txCtx context.Context) error) error {
	if _, ok := txStateFromContext(ctx); ok {
		return fn(ctx)
	}
	state := &txState{}
	txCtx := context.WithValue(ctx, txCtxKey{}, state)
	if err := fn(txCtx); err != nil {
		return err
	}
	state.runAfterCommit()
	return nil
}

func txStateFromContext(ctx context.Context) (*txState, bool) {
	if ctx == nil {
		return nil, false
	}
	state, ok := ctx.Value(txCtxKey{}).(*txState)
	return state, ok && state != nil
}

// AcquireAdvisoryXactLock acquires a PostgreSQL transaction-scoped advisory lock.
// When called inside a real pgx transaction it executes pg_advisory_xact_lock(key);
// outside a real pgx transaction (e.g. unit tests using WithSimulatedTx) it is a no-op.
func AcquireAdvisoryXactLock(ctx context.Context, key int64) error {
	tx, ok := TxFromContext(ctx)
	if !ok {
		return nil
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		return fmt.Errorf("acquire advisory lock %d: %w", key, err)
	}
	return nil
}

// InTx reports whether ctx currently carries an active database transaction.
func InTx(ctx context.Context) bool {
	_, ok := TxFromContext(ctx)
	return ok
}

// TxFromContext returns the active pgx.Tx carried in ctx, if any.
func TxFromContext(ctx context.Context) (pgx.Tx, bool) {
	state, ok := txStateFromContext(ctx)
	if !ok || state.tx == nil {
		return nil, false
	}
	return state.tx, true
}

// Executor returns the active transaction from ctx or falls back to the connection pool.
func Executor(ctx context.Context, pool *pgxpool.Pool) DBTX {
	if tx, ok := TxFromContext(ctx); ok {
		return tx
	}
	if pool == nil {
		return nil
	}
	return pool
}

// Migrate runs embedded Goose SQL migrations up to the latest version.
func Migrate(ctx context.Context, pool *pgxpool.Pool, migrationsFS fs.FS) error {
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()

	// A PostgreSQL session advisory lock serializes concurrent instances that start with
	// auto_migrate enabled, so only one applies pending migrations while the others wait.
	// The lock is scoped to the target schema (where goose keeps its version table), so independent
	// schemas in one database never block each other; waiters poll every second for up to 5 minutes.
	var schema string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return fmt.Errorf("resolve migration schema: %w", err)
	}
	locker, err := lock.NewPostgresSessionLocker(
		lock.WithLockID(migrationLockID(schema)),
		lock.WithLockTimeout(1, 300),
	)
	if err != nil {
		return fmt.Errorf("init goose session locker: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrationsFS, goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("init goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply database migrations: %w", err)
	}
	return nil
}

// migrationLockID derives a stable advisory lock key for schema's migrations.
func migrationLockID(schema string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("tianshu:goose:" + schema))
	// Clear the sign bit so migration keys never collide with negative per-user lock keys.
	return int64(h.Sum64() &^ (uint64(1) << 63))
}

// RunExclusive runs fn only when this process obtains the session-level advisory lock key, so
// periodic background jobs execute on exactly one instance at a time across a multi-instance
// deployment. It returns ran=false without error when another holder owns the lock.
// fn uses the regular pool; the lock lives on a dedicated connection released afterwards.
func RunExclusive(ctx context.Context, pool *pgxpool.Pool, key int64, fn func(ctx context.Context) error) (bool, error) {
	if pool == nil {
		return false, errors.New("run exclusive: pool must not be nil")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("run exclusive: acquire connection: %w", err)
	}
	defer conn.Release()

	var acquired bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
		return false, fmt.Errorf("run exclusive: try advisory lock %d: %w", key, err)
	}
	if !acquired {
		return false, nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, unlockErr := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", key); unlockErr != nil {
			// Closing the connection drops every session lock it holds, so a failed unlock can never
			// leak the lock back into the pool.
			_ = conn.Conn().Close(unlockCtx)
		}
	}()
	return true, fn(ctx)
}
