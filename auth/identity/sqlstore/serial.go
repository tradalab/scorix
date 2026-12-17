package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"sync"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

// Serial is an identity.Serializer on db. It joins the unit of work ctx carries, or starts
// one, so fn writes in the transaction that takes the lock: a transaction-scoped advisory lock
// on Postgres, held until the unit ends, and on SQLite a mutex per database taken after it.
type Serial struct{ DB *sqlx.DB }

var _ identity.Serializer = Serial{}

func NewSerial(db *sqlx.DB) Serial { return Serial{DB: db} }

var sqliteSerials sync.Map

func (s Serial) Serialize(ctx context.Context, key string, fn func(context.Context) error) (err error) {
	ctx, end := identity.Atomic(ctx)
	defer end(&err)
	tx, err := unitTx(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: serialize %s: %w", key, err)
	}
	if isPostgres(s.DB) {
		if tx == nil {
			return s.advisory(ctx, key, fn)
		}
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryKey("serial", key)); err != nil {
			return fmt.Errorf("sqlstore: serialize %s: %w", key, err)
		}
		return fn(ctx)
	}
	v, _ := sqliteSerials.LoadOrStore(s.DB.DB, &identity.ProcessSerializer{})
	return v.(*identity.ProcessSerializer).Serialize(ctx, key, fn)
}

func (s Serial) advisory(ctx context.Context, key string, fn func(context.Context) error) (err error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return fmt.Errorf("sqlstore: serialize %s: %w", key, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryKey("serial", key)); err != nil {
		return fmt.Errorf("sqlstore: serialize %s: %w", key, err)
	}
	if err = fn(ctx); err != nil {
		return err
	}
	return tx.Commit()
}
