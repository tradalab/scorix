package sqlstore_test

import (
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
)

func TestSQLPasskeys(t *testing.T) {
	eachBackend(t, func(t *testing.T, open func(t *testing.T) *sqlx.DB) {
		identitytest.RunPasskeys(t, identitytest.PasskeysBackend{New: func(t *testing.T) identity.PasskeyStore { return sqlstore.NewPasskeys(open(t)) }})
	})
}
