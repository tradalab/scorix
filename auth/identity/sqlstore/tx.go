package sqlstore

import (
	"context"
	"database/sql"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

func unitTx(ctx context.Context, db *sqlx.DB) (*sqlx.Tx, error) {
	tx, err := identity.TxFor(ctx, db.DB, func(ctx context.Context) (identity.Tx, error) { return db.BeginTxx(ctx, nil) })
	if err != nil || tx == nil {
		return nil, err
	}
	return tx.(*sqlx.Tx), nil
}

type conn struct {
	db  *sqlx.DB
	tx  *sqlx.Tx
	err error
}

type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	Rebind(query string) string
}

func onDB(ctx context.Context, db *sqlx.DB) conn {
	tx, err := unitTx(ctx, db)
	return conn{db: db, tx: tx, err: err}
}

func (c conn) ext() sqlx.ExtContext {
	if c.tx != nil {
		return c.tx
	}
	return c.db
}

func (c conn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.ext().ExecContext(ctx, query, args...)
}

func (c conn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.ext().QueryContext(ctx, query, args...)
}

type failedRow struct{ err error }

func (r failedRow) Scan(...any) error { return r.err }

func (c conn) QueryRowContext(ctx context.Context, query string, args ...any) row {
	switch {
	case c.err != nil:
		return failedRow{c.err}
	case c.tx != nil:
		return c.tx.QueryRowContext(ctx, query, args...)
	}
	return c.db.QueryRowContext(ctx, query, args...)
}

func (c conn) GetContext(ctx context.Context, dest any, query string, args ...any) error {
	if c.err != nil {
		return c.err
	}
	return sqlx.GetContext(ctx, c.ext(), dest, query, args...)
}

func (c conn) SelectContext(ctx context.Context, dest any, query string, args ...any) error {
	if c.err != nil {
		return c.err
	}
	return sqlx.SelectContext(ctx, c.ext(), dest, query, args...)
}

func begin(ctx context.Context, db *sqlx.DB) (tx *sqlx.Tx, commit func() error, rollback func() error, err error) {
	if tx, err = unitTx(ctx, db); err != nil {
		return nil, nil, nil, err
	}
	if tx != nil {
		return tx, func() error { return nil }, func() error { return nil }, nil
	}
	if tx, err = db.BeginTxx(ctx, nil); err != nil {
		return nil, nil, nil, err
	}
	return tx, tx.Commit, tx.Rollback, nil
}

func (c conn) Rebind(query string) string { return c.db.Rebind(query) }
