// Package provider opens every store web sign-in needs on one SQL database, for
// auth.Options.Store.
package provider

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/identity/passkey"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/secrets"
	"github.com/tradalab/scorix/singleinstance"
)

var drivers = map[string]string{
	"sqlite":   "sqlite",
	"sqlite3":  "sqlite",
	"postgres": "postgres",
	"pgx":      "postgres",
}

var errNotOpen = errors.New("provider: the database is not open yet")

// New opens scorix's identity tables on the database db returns, migrating them first. dialect
// is "sqlite" or "postgres", or the driver name "sqlite3" or "pgx". The OIDC id_token and second
// factor secrets are sealed with SCORIX_MASTER_KEY, else the app's keychain entry.
func New(db func() *sql.DB, dialect string) backend.Opener {
	var (
		mu       sync.Mutex
		migrated bool
	)
	return func(ctx context.Context, o backend.OpenOptions) (backend.Backend, error) {
		kind, ok := drivers[dialect]
		if !ok {
			return backend.Backend{}, fmt.Errorf("provider: dialect %q is not sqlite or postgres", dialect)
		}
		raw := db()
		if raw == nil {
			return backend.Backend{}, errNotOpen
		}
		if n := raw.Stats().MaxOpenConnections; kind == "postgres" && n > 0 && n < minPostgresConns {
			return backend.Backend{}, fmt.Errorf("provider: Postgres needs %d connections or more, since a lock holds one while its work uses others; the pool allows %d (raise the sqlx max_open_conns)", minPostgresConns, n)
		}
		x := sqlx.NewDb(raw, kind)
		mu.Lock()
		defer mu.Unlock()
		if !migrated {
			if err := sqlstore.Migrate(ctx, x, kind); err != nil {
				return backend.Backend{}, err
			}
			if err := local.Migrate(ctx, x, kind); err != nil {
				return backend.Backend{}, err
			}
			migrated = true
		}
		if n := raw.Stats().MaxOpenConnections; o.Serve && kind == "sqlite" && n != 1 {
			return backend.Backend{}, fmt.Errorf("provider: SQLite serves from one connection, so the identity tables never see a write half done; the pool allows %d (set the sqlx max_open_conns to 1)", n)
		}
		release, err := hold(ctx, x, kind, o.Serve)
		if err != nil {
			return backend.Backend{}, err
		}
		b := build(x, seal(o.Service), release)
		b.Shared = kind == "postgres"
		return b, nil
	}
}

const minPostgresConns = 3

func build(db *sqlx.DB, sealed *secrets.Store, release func()) backend.Backend {
	users := sqlstore.NewUsers(db)
	teams := sqlstore.NewTeams(db)
	b := backend.Backend{
		Accounts: users,
		Stores: identity.Stores{Teams: teams, Bindings: teams, Tokens: sqlstore.NewTokens(db),
			Audit: sqlstore.NewAudit(db), Passkeys: sqlstore.NewPasskeys(db), Outbox: sqlstore.NewOutbox(db),
			Pending: sqlstore.NewPending(db, sealed), Serial: sqlstore.NewSerial(db), Notices: sqlstore.NewNotices(db)},
		Passkeys: func(rpID, name string, origins []string) (identity.WebAuthn, error) {
			return passkey.New(passkey.Config{RPID: rpID, Name: name, Origins: origins})
		},
		Authz: func(roles []authz.Role, extra backend.RoleSource) (authz.Engine, authz.SubjectFunc, error) {
			var bindings identity.RoleBindingStore = teams
			if extra != nil {
				bindings = withExtra{RoleBindingStore: teams, extra: extra}
			}
			e := local.NewSQL(roles, db, local.Stores{Users: users, Teams: teams, Bindings: bindings})
			return e, e.Subject, nil
		},
		Jobs:    users,
		Bus:     users,
		Release: release,
		Rekey: func(ctx context.Context, from, to *secrets.Store) (int, error) {
			return sqlstore.Rekey(ctx, db, from, to)
		},
	}
	if sealed == nil {
		logger.Warn("scorix identity: web sessions drop the OIDC id_token: no SCORIX_MASTER_KEY or keychain to seal it with, so sign-out at the provider goes without id_token_hint")
		b.Sessions = unsealed{sqlstore.New(db, nil)}
		b.Stores.MFA = noSeal{sqlstore.NewMFA(db, nil)}
		logger.Warn("scorix identity: sign-in steps in progress are sealed with a key only this process holds, so a step begun on another replica or before a restart fails; set SCORIX_MASTER_KEY to share one")
		return b
	}
	b.Sessions = sqlstore.New(db, sealed)
	b.Stores.MFA = sqlstore.NewMFA(db, sealed)
	return b
}

func seal(service string) *secrets.Store {
	if os.Getenv("SCORIX_MASTER_KEY") == "" && service == "" {
		return nil
	}
	s, err := secrets.OpenFromEnv(service, "SCORIX_MASTER_KEY")
	if err != nil {
		logger.Warn("scorix identity: no secrets store opened", "error", err)
		return nil
	}
	return s
}

func hold(ctx context.Context, db *sqlx.DB, kind string, serve bool) (func(), error) {
	where := placeOf(ctx, db, kind)
	sum := sha256.Sum256([]byte(where))
	lock, err := singleinstance.Acquire("scorix-db-"+hex.EncodeToString(sum[:12]), func([]string) {})
	switch {
	case errors.Is(err, singleinstance.ErrAlreadyRunning) && serve:
		return func() {}, nil
	case errors.Is(err, singleinstance.ErrAlreadyRunning):
		return nil, fmt.Errorf("the app is running on %s; quit it first, then run this again", where)
	case err != nil && serve:
		logger.Warn("scorix identity: the database lock was not taken; the admin command line cannot tell the app runs", "error", err)
		return func() {}, nil
	case err != nil:
		return nil, err
	}
	return lock.Release, nil
}

func placeOf(ctx context.Context, db *sqlx.DB, kind string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if kind == "postgres" {
		var where string
		if err := db.QueryRowContext(ctx, `SELECT current_database() || '@' || coalesce(host(inet_server_addr()), 'local') || ':' || coalesce(inet_server_port(), 0)`).Scan(&where); err == nil {
			return "postgres " + where
		}
		return "postgres"
	}
	var (
		seq        int
		name, file string
	)
	if err := db.QueryRowContext(ctx, `SELECT seq, name, file FROM pragma_database_list WHERE name = 'main'`).Scan(&seq, &name, &file); err != nil || file == "" {
		return fmt.Sprintf("sqlite memory %p", db.DB)
	}
	return file
}

type withExtra struct {
	identity.RoleBindingStore
	extra backend.RoleSource
}

func (w withExtra) RolesOf(ctx context.Context, userID string) ([]string, error) {
	roles, err := w.RoleBindingStore.RolesOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, r := range w.extra(ctx, userID) {
		if !slices.Contains(roles, r) {
			roles = append(roles, r)
		}
	}
	return roles, nil
}

func (w withExtra) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	if sw, ok := w.RoleBindingStore.(authz.Sweeper); ok {
		return sw.SweepExpired(ctx, now)
	}
	return 0, nil
}

type unsealed struct {
	*sqlstore.Store
}

func (u unsealed) Put(ctx context.Context, s identity.Session) error {
	s.IDToken = ""
	return u.Store.Put(ctx, s)
}

type noSeal struct {
	identity.MFAStore
}

func (noSeal) PutFactor(context.Context, identity.Factor) error { return identity.ErrNoSeal }
