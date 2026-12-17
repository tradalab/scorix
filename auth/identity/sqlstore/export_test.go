package sqlstore

import (
	"context"

	"github.com/jmoiron/sqlx"
)

func MigrateDownTo(ctx context.Context, db *sqlx.DB, dialect string, version int64) error {
	p, err := migrations(ctx, db, dialect)
	if err != nil {
		return err
	}
	_, err = p.DownTo(ctx, version)
	return err
}
