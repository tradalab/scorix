// Package sqlx is the database module, runtime counterpart to `scorix generate model`.
package sqlx

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite" // registers the default "sqlite" driver

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
)

// `env`-tagged fields are runtime-overridable (env name SCORIX_MODULE_SQLX_<KEY>;
// precedence env > runtime_file > embedded > default). DSN is `secret` (env-only +
// masked) since in server mode it carries credentials.
type Config struct {
	Driver string `json:"driver" env:""` // database/sql register name; non-sqlite needs RegisterDriver + blank import
	DSN    string `json:"dsn" env:",secret"`

	MaxOpenConns           int `json:"max_open_conns" env:""`
	MaxIdleConns           int `json:"max_idle_conns" env:""`
	ConnMaxLifetimeMinutes int `json:"conn_max_lifetime_minutes" env:""`

	SlowQueryThresholdMs int `json:"slow_query_threshold_ms" env:""` // 0 disables
}

func (c *Config) defaults() {
	if c.Driver == "" {
		c.Driver = "sqlite"
	}
	if c.DSN == "" {
		if isSQLite(c.Driver) {
			c.DSN = "app.dat"
		} else {
			c.DSN = "default"
		}
	}
	if c.MaxOpenConns == 0 {
		if isSQLite(c.Driver) {
			c.MaxOpenConns = 1 // SQLite: single writer
		} else {
			c.MaxOpenConns = 10
		}
	}
	if c.MaxIdleConns == 0 {
		if isSQLite(c.Driver) {
			c.MaxIdleConns = 1
		} else {
			c.MaxIdleConns = 2
		}
	}
	if c.SlowQueryThresholdMs == 0 {
		c.SlowQueryThresholdMs = 200
	}
}

// maskDSN strips the password for safe logging (URL and MySQL user:pass@ forms).
func maskDSN(dsn string) string {
	if i := strings.Index(dsn, "://"); i >= 0 {
		rest := dsn[i+3:]
		at := strings.LastIndex(rest, "@")
		if at < 0 {
			return dsn
		}
		userinfo := rest[:at]
		colon := strings.Index(userinfo, ":")
		if colon < 0 {
			return dsn
		}
		return dsn[:i+3] + userinfo[:colon] + ":***" + rest[at:]
	}
	if at := strings.Index(dsn, "@"); at >= 0 {
		userinfo := dsn[:at]
		colon := strings.Index(userinfo, ":")
		if colon < 0 {
			return dsn
		}
		return userinfo[:colon] + ":***" + dsn[at:]
	}
	return dsn
}

func isSQLite(driver string) bool {
	return driver == "sqlite3" || driver == "sqlite"
}

type DriverInitializer func(dsn string) (*sqlx.DB, error)

type InitScript func(ctx context.Context, db *sqlx.DB) error

type Option func(*Module)

// WithSchema runs the script on every OnLoad, so it MUST be idempotent (CREATE
// TABLE IF NOT EXISTS). SQLite takes multi-statement scripts; MySQL/Postgres may need splitting.
func WithSchema(script string) Option {
	return func(m *Module) {
		if script == "" {
			return
		}
		m.initScripts = append(m.initScripts, func(ctx context.Context, db *sqlx.DB) error {
			_, err := db.ExecContext(ctx, script)
			return err
		})
	}
}

// WithDriver names the driver to open when neither the manifest nor the
// environment says. Generated wiring passes model.dialect here so the dialect
// the SQL was built for cannot disagree with the connection that opens.
func WithDriver(name string) Option {
	return func(m *Module) { m.defaultDriver = name }
}

func WithInitScript(fn InitScript) Option {
	return func(m *Module) {
		if fn == nil {
			return
		}
		m.initScripts = append(m.initScripts, fn)
	}
}

// Conn is the contract generated model code requires; *sqlx.DB and *sqlx.Tx both
// satisfy it, so From(ctx) can swap in a Tx without changing model signatures.
type Conn interface {
	sqlx.ExtContext
	Rebind(query string) string
}

type txCtxKey struct{}

func WithTxCtx(ctx context.Context, tx *sqlx.Tx) context.Context {
	return context.WithValue(ctx, txCtxKey{}, tx)
}

// From returns the Tx in ctx if any, else fallback().
func From(ctx context.Context, fallback func() Conn) Conn {
	if tx, ok := ctx.Value(txCtxKey{}).(*sqlx.Tx); ok && tx != nil {
		return tx
	}
	return fallback()
}

// WithTx runs fn in a transaction: commit on nil, rollback on error or panic. The
// wrapped ctx carries the Tx so generated model calls join it automatically.
func (m *Module) WithTx(ctx context.Context, fn func(context.Context) error) (err error) {
	db, dbErr := m.readDB()
	if dbErr != nil {
		return dbErr
	}
	tx, beginErr := db.BeginTxx(ctx, nil)
	if beginErr != nil {
		return fmt.Errorf("sqlx: begin tx: %w", beginErr)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(WithTxCtx(ctx, tx)); err != nil {
		return err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return fmt.Errorf("sqlx: commit tx: %w", commitErr)
	}
	return nil
}

type Module struct {
	cfg           Config
	defaultDriver string
	db            *sqlx.DB
	drivers       map[string]DriverInitializer
	initScripts   []InitScript
	mu            sync.RWMutex
}

// New pre-registers the "sqlite" (modernc) and "pgx" (Postgres) drivers; add others via RegisterDriver.
func New(opts ...Option) *Module {
	m := &Module{
		drivers: make(map[string]DriverInitializer),
	}
	m.RegisterDriver("sqlite", defaultSqliteInit)
	m.RegisterDriver("pgx", pgxInit)
	for _, opt := range opts {
		opt(m)
	}
	return m
}

func (m *Module) resolveDriver() {
	if m.cfg.Driver == "" {
		m.cfg.Driver = m.defaultDriver
	}
	m.cfg.defaults()
}

func defaultSqliteInit(dsn string) (*sqlx.DB, error) {
	if err := sqliteUnsupported(); err != nil {
		return nil, err
	}
	return sqlx.Connect("sqlite", dsn)
}

func pgxInit(dsn string) (*sqlx.DB, error) {
	return sqlx.Connect("pgx", dsn)
}

// RegisterDriver maps driver name (must match modules.sqlx.driver) to an opener; call before OnLoad.
func (m *Module) RegisterDriver(name string, init DriverInitializer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drivers[name] = init
}

func (m *Module) Name() string    { return "sqlx" }
func (m *Module) Version() string { return "1.0.0" }

// DB returns nil before OnLoad opens the database, and a closed handle after OnUnload.
func (m *Module) DB() *sqlx.DB {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.db
}

// SQL is the database/sql handle under DB, nil before OnLoad completes.
func (m *Module) SQL() *sql.DB {
	if db := m.DB(); db != nil {
		return db.DB
	}
	return nil
}

// Returns an untyped nil when DB is nil - a *sqlx.DB(nil) boxed in Conn compares non-nil.
func (m *Module) Conn() Conn {
	db := m.DB()
	if db == nil {
		return nil
	}
	return db
}

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[sqlx] loading (v%s)", m.Version()))

	if err := ctx.Decode(&m.cfg); err != nil {
		return fmt.Errorf("[sqlx] decode config: %w", err)
	}
	named := m.cfg
	if err := ctx.ApplyOverrides(&named); err != nil {
		return fmt.Errorf("[sqlx] apply overrides: %w", err)
	}
	m.cfg.Driver = named.Driver
	m.resolveDriver()

	if err := ctx.ApplyOverrides(&m.cfg); err != nil {
		return fmt.Errorf("[sqlx] apply overrides: %w", err)
	}

	m.mu.RLock()
	init, ok := m.drivers[m.cfg.Driver]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("[sqlx] unknown driver %q. Register it via Module.RegisterDriver before app.Run()", m.cfg.Driver)
	}

	dsn := m.cfg.DSN
	dbDesc := m.cfg.Driver

	// SQLite: relative DSN resolves against DataDir; mkdir parent for first run.
	if isSQLite(m.cfg.Driver) {
		if !filepath.IsAbs(dsn) && dsn != ":memory:" {
			dsn = filepath.Join(ctx.DataDir, dsn)
		}
		if dsn != ":memory:" {
			if err := os.MkdirAll(filepath.Dir(dsn), 0o755); err != nil {
				return fmt.Errorf("[sqlx] create sqlite data dir: %w", err)
			}
		}
		dbDesc = "sqlite at " + dsn
	}

	db, err := init(dsn)
	if err != nil {
		return fmt.Errorf("[sqlx] open %s: %w", dbDesc, err)
	}

	db.SetMaxOpenConns(m.cfg.MaxOpenConns)
	db.SetMaxIdleConns(m.cfg.MaxIdleConns)
	if m.cfg.ConnMaxLifetimeMinutes > 0 {
		db.SetConnMaxLifetime(time.Duration(m.cfg.ConnMaxLifetimeMinutes) * time.Minute)
	}

	m.mu.Lock()
	m.db = db
	m.mu.Unlock()
	loaded := false
	defer func() {
		if !loaded {
			_ = db.Close()
		}
	}()

	loggedDesc := dbDesc
	if !isSQLite(m.cfg.Driver) {
		loggedDesc = m.cfg.Driver + " at " + maskDSN(m.cfg.DSN)
	}
	logger.Info(fmt.Sprintf("[sqlx] connected: %s (pool max_open=%d max_idle=%d slow_query=%dms)",
		loggedDesc, m.cfg.MaxOpenConns, m.cfg.MaxIdleConns, m.cfg.SlowQueryThresholdMs))

	if len(m.initScripts) > 0 {
		loadCtx := context.Background()
		for i, fn := range m.initScripts {
			if err := fn(loadCtx, db); err != nil {
				return fmt.Errorf("[sqlx] init script %d: %w", i+1, err)
			}
		}
		logger.Info(fmt.Sprintf("[sqlx] ran %d init script(s)", len(m.initScripts)))
	}

	module.Expose(m, "Query", ctx.IPC, module.AtDevice())
	module.Expose(m, "Exec", ctx.IPC, module.AtDevice())
	module.Expose(m, "Ping", ctx.IPC, module.AtDevice())
	module.Expose(m, "Stats", ctx.IPC, module.AtDevice())

	loaded = true
	return nil
}

func (m *Module) OnStart() error {
	logger.Info("[sqlx] started")
	return nil
}

func (m *Module) OnStop() error {
	logger.Info("[sqlx] stopping")
	return nil
}

// OnUnload closes the database OnLoad opened. Closing on stop instead left a
// module that was loaded but never started holding the file open, which on
// Windows keeps it locked until the process exits.
func (m *Module) OnUnload() error {
	m.mu.Lock()
	db := m.db
	m.mu.Unlock()
	if db != nil {
		if err := db.Close(); err != nil {
			logger.Error(fmt.Sprintf("[sqlx] close error: %v", err))
		}
	}
	logger.Info("[sqlx] unloaded")
	return nil
}

type SQLRequest struct {
	SQL  string `json:"sql"`
	Args []any  `json:"args,omitempty"`
}

// JS: scorix.invoke("mod:sqlx:Query", {sql, args}).
func (m *Module) Query(ctx context.Context, req SQLRequest) ([]map[string]any, error) {
	db, err := m.readDB()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	defer m.logSlow("Query", req.SQL, start)

	rows, err := db.QueryxContext(ctx, req.SQL, req.Args...)
	if err != nil {
		return nil, fmt.Errorf("sqlx: query: %w", err)
	}
	defer rows.Close()
	return scanRows(rows)
}

type ExecResult struct {
	RowsAffected int64 `json:"rows_affected"`
	LastInsertID int64 `json:"last_insert_id"`
}

// JS: scorix.invoke("mod:sqlx:Exec", {sql, args}). INSERT/UPDATE/DELETE/DDL.
func (m *Module) Exec(ctx context.Context, req SQLRequest) (*ExecResult, error) {
	db, err := m.readDB()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	defer m.logSlow("Exec", req.SQL, start)

	if strings.TrimSpace(req.SQL) == "" {
		return nil, errNoStatement
	}
	res, err := db.ExecContext(ctx, req.SQL, req.Args...)
	if err != nil {
		return nil, fmt.Errorf("sqlx: exec: %w", err)
	}
	return execResult(res)
}

var errNoStatement = fault.New(fault.CodeInvalid, "sqlx: exec: the SQL holds no statement")

func execResult(res sql.Result) (out *ExecResult, err error) {
	defer func() {
		if recover() != nil {
			out, err = nil, errNoStatement
		}
	}()
	out = &ExecResult{}
	if n, e := res.RowsAffected(); e == nil {
		out.RowsAffected = n
	}
	if id, e := res.LastInsertId(); e == nil {
		out.LastInsertID = id
	}
	return out, nil
}

type PingResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

func (m *Module) Ping(ctx context.Context) (*PingResult, error) {
	db, err := m.readDB()
	if err != nil {
		return &PingResult{OK: false, Message: err.Error()}, nil
	}
	if err := db.PingContext(ctx); err != nil {
		return &PingResult{OK: false, Message: err.Error()}, nil
	}
	return &PingResult{OK: true}, nil
}

type DBStats struct {
	MaxOpenConnections int `json:"max_open_connections"`
	OpenConnections    int `json:"open_connections"`
	InUse              int `json:"in_use"`
	Idle               int `json:"idle"`
	WaitCount          int `json:"wait_count"`
}

func (m *Module) Stats(_ context.Context) (*DBStats, error) {
	db, err := m.readDB()
	if err != nil {
		return nil, err
	}
	s := db.Stats()
	return &DBStats{
		MaxOpenConnections: s.MaxOpenConnections,
		OpenConnections:    s.OpenConnections,
		InUse:              s.InUse,
		Idle:               s.Idle,
		WaitCount:          int(s.WaitCount),
	}, nil
}

// logSlow logs queries over the threshold; args are never logged (may hold credentials).
func (m *Module) logSlow(op, sqlText string, start time.Time) {
	threshold := m.cfg.SlowQueryThresholdMs
	if threshold <= 0 {
		return
	}
	elapsed := time.Since(start)
	if elapsed < time.Duration(threshold)*time.Millisecond {
		return
	}
	const maxSQLLen = 512
	if len(sqlText) > maxSQLLen {
		sqlText = sqlText[:maxSQLLen] + "...(truncated)"
	}
	logger.Info(fmt.Sprintf("[sqlx] slow %s took %s: %s", op, elapsed.Round(time.Millisecond), sqlText))
}

func (m *Module) readDB() (*sqlx.DB, error) {
	m.mu.RLock()
	db := m.db
	m.mu.RUnlock()
	if db == nil {
		return nil, fmt.Errorf("sqlx: database not ready")
	}
	return db, nil
}

func scanRows(rows *sqlx.Rows) ([]map[string]any, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, 0)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			// SQLite scans TEXT as []byte into any - coerce to string for the JS payload.
			if b, ok := vals[i].([]byte); ok {
				row[col] = string(b)
			} else {
				row[col] = vals[i]
			}
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (m *Module) Capability() string { return "db" }
