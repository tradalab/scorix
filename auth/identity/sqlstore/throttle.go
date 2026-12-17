package sqlstore

import (
	"context"
	"fmt"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

var _ identity.ThrottleSweeper = (*Users)(nil)

// Sweep deletes the throttle keys whose last failure is before olderThan.
func (s *Users) Sweep(ctx context.Context, olderThan time.Time) (int, error) {
	res, err := onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(`DELETE FROM scorix_throttle WHERE last_at < ?`), micro(olderThan))
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep throttle: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}
