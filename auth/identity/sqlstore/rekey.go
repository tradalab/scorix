package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/secrets"
)

// ErrReplicaRunning refuses a rekey while an app process serves the same Postgres database: it
// would keep sealing with the old key.
var ErrReplicaRunning = errors.New("sqlstore: the app is running on this database; stop every replica before changing the master key")

var servingKey = advisoryKey("scorix_serving", "")

// Rekey re-seals every value scorix sealed in db from one key to the other in one transaction. A
// value from does not open fails it all, except a pending sign-in step while from opens another
// value: that step is dropped. A running Postgres replica is ErrReplicaRunning.
func Rekey(ctx context.Context, db *sqlx.DB, from, to *secrets.Store) (n int, err error) {
	if from == nil || to == nil {
		return 0, errors.New("sqlstore: rekey needs the old and the new key")
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sqlstore: rekey: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := noReplicaRuns(ctx, db, tx); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, tx.Rebind(`DELETE FROM scorix_pending WHERE expires_at <= ?`), micro(time.Now())); err != nil {
		return 0, fmt.Errorf("sqlstore: rekey: %w", err)
	}
	dropped := 0
	for _, t := range []struct {
		table, key, column string
		drop               bool
	}{
		{"scorix_mfa", "user_id || ' ' || kind", "secret", false},
		{"scorix_session", "id", "id_token", false},
		{"scorix_pending", "kind || ' ' || id", "value", true},
	} {
		m, unopened, err := rekeyColumn(ctx, tx, t.table, t.key, t.column, t.drop, from, to)
		if err != nil {
			return 0, err
		}
		n, dropped = n+m, dropped+unopened
	}
	if n == 0 && dropped > 0 {
		return 0, fmt.Errorf("sqlstore: rekey: the old key opens none of the %d sealed values; nothing changed", dropped)
	}
	if err = tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqlstore: rekey: %w", err)
	}
	return n, nil
}

func noReplicaRuns(ctx context.Context, db *sqlx.DB, tx *sqlx.Tx) error {
	if !isPostgres(db) {
		return nil
	}
	var free bool
	if err := tx.GetContext(ctx, &free, `SELECT pg_try_advisory_xact_lock($1)`, servingKey); err != nil {
		return fmt.Errorf("sqlstore: rekey: %w", err)
	}
	if !free {
		return ErrReplicaRunning
	}
	return nil
}

func rekeyColumn(ctx context.Context, tx *sqlx.Tx, table, key, column string, drop bool, from, to *secrets.Store) (n, dropped int, err error) {
	type row struct {
		Key   any    `db:"k"`
		Value string `db:"v"`
	}
	var rows []row
	if err := tx.SelectContext(ctx, &rows, `SELECT `+key+` AS k, `+column+` AS v FROM `+table); err != nil {
		return 0, 0, fmt.Errorf("sqlstore: rekey %s: %w", table, err)
	}
	for _, r := range rows {
		if !secrets.IsEncrypted(r.Value) {
			continue
		}
		plain, err := from.DecryptString(r.Value)
		if err != nil && drop {
			if _, err := tx.ExecContext(ctx, tx.Rebind(`DELETE FROM `+table+` WHERE `+key+` = ?`), r.Key); err != nil {
				return 0, 0, fmt.Errorf("sqlstore: rekey %s: %w", table, err)
			}
			dropped++
			continue
		}
		if err != nil {
			return 0, 0, fmt.Errorf("sqlstore: rekey %s: a value does not open with the old key: %w", table, err)
		}
		sealed, err := to.EncryptString(plain)
		if err != nil {
			return 0, 0, fmt.Errorf("sqlstore: rekey %s: %w", table, err)
		}
		if _, err := tx.ExecContext(ctx, tx.Rebind(`UPDATE `+table+` SET `+column+` = ? WHERE `+key+` = ?`), sealed, r.Key); err != nil {
			return 0, 0, fmt.Errorf("sqlstore: rekey %s: %w", table, err)
		}
		n++
	}
	return n, dropped, nil
}
