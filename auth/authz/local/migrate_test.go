package local_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/authz"
)

const legacyGrantTables = `
CREATE TABLE scorix_grant (
  subject_kind TEXT NOT NULL,
  subject_id TEXT NOT NULL,
  resource_type TEXT NOT NULL,
  resource_id TEXT NOT NULL,
  role TEXT NOT NULL,
  created_by TEXT NOT NULL DEFAULT '',
  created BIGINT NOT NULL,
  PRIMARY KEY (subject_kind, subject_id, resource_type, resource_id, role)
);
CREATE INDEX scorix_grant_resource ON scorix_grant (resource_type, resource_id);
CREATE TABLE scorix_resource_parent (
  type TEXT NOT NULL,
  id TEXT NOT NULL,
  parent_type TEXT NOT NULL,
  parent_id TEXT NOT NULL,
  PRIMARY KEY (type, id, parent_type, parent_id)
);
CREATE INDEX scorix_resource_parent_parent ON scorix_resource_parent (parent_type, parent_id);
INSERT INTO scorix_grant (subject_kind, subject_id, resource_type, resource_id, role, created_by, created)
  VALUES ('user', 'ana', 'group', 'g', 'viewer', 'user:root', 1);
INSERT INTO scorix_resource_parent (type, id, parent_type, parent_id) VALUES ('connection', 'b', 'group', 'g');
`

const legacyExpiry = `
ALTER TABLE scorix_grant ADD COLUMN expires_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX scorix_grant_expires ON scorix_grant (expires_at) WHERE expires_at <> 0;
`

func rawDB(t *testing.T, dialect string) *sqlx.DB {
	t.Helper()
	if dialect == "sqlite" {
		db, err := sqlx.Connect("sqlite", filepath.Join(t.TempDir(), "app.dat"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SCORIX_TEST_POSTGRES_DSN to run against Postgres")
	}
	admin, err := sqlx.Connect("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("scorix_adopt_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := sqlx.Connect("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`)
		_ = admin.Close()
	})
	return db
}

func execAll(t *testing.T, db *sqlx.DB, script string) {
	t.Helper()
	for _, stmt := range strings.Split(script, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func TestAuthzMigrationsAdoptTablesCreatedByOlderIdentityMigrations(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		for _, stage := range []string{"after identity 00007", "between identity 00003 and 00007"} {
			t.Run(dialect+" "+stage, func(t *testing.T) {
				ctx := context.Background()
				db := rawDB(t, dialect)
				if err := sqlstore.Migrate(ctx, db, dialect); err != nil {
					t.Fatal(err)
				}
				execAll(t, db, legacyGrantTables)
				if stage == "after identity 00007" {
					execAll(t, db, legacyExpiry)
				}
				for range 2 {
					if err := local.Migrate(ctx, db, dialect); err != nil {
						t.Fatal(err)
					}
				}
				var version int64
				if err := db.Get(&version, `SELECT max(version_id) FROM `+local.VersionTable); err != nil || version < 1 {
					t.Fatalf("version %d, %v", version, err)
				}
				rel := local.NewSQLRelations(db)
				gs, _, err := rel.ListGrants(ctx, local.GrantQuery{SubjectKind: identity.SubjectUser, SubjectID: "ana"})
				if err != nil || len(gs) != 1 || gs[0].Role != "viewer" || gs[0].CreatedBy != "user:root" {
					t.Fatalf("the adopted grant: %+v, %v", gs, err)
				}
				parents, err := rel.Parents(ctx, []authz.Entity{{Type: "connection", ID: "b"}})
				if err != nil || len(parents) != 1 || parents[0].ID != "g" {
					t.Fatalf("the adopted parent: %+v, %v", parents, err)
				}
				soon := time.Now().Add(time.Hour)
				if err := rel.PutGrant(ctx, local.Grant{SubjectKind: identity.SubjectUser, SubjectID: "bo", ResourceType: "group", ResourceID: "g",
					Role: "viewer", Created: time.Now(), Expires: soon}); err != nil {
					t.Fatal(err)
				}
				gs, _, err = rel.ListGrants(ctx, local.GrantQuery{SubjectKind: identity.SubjectUser, SubjectID: "bo"})
				if err != nil || len(gs) != 1 || gs[0].Expires.UnixMicro() != soon.UnixMicro() {
					t.Fatalf("a grant with an expiry on the adopted table: %+v, %v", gs, err)
				}
				e := local.NewSQL(viewerRoles, db, sqlStores(db))
				d, err := e.Check(ctx, authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "read", Resource: authz.Entity{Type: "connection", ID: "b"}})
				if err != nil || !d.Allow {
					t.Fatalf("a grant on the adopted parent reaches its child: %+v, %v", d, err)
				}
			})
		}
	}
}

func TestAFreshDatabaseGetsTheGrantTablesFromAuthzMigrationsAlone(t *testing.T) {
	ctx := context.Background()
	db := rawDB(t, "sqlite")
	if err := sqlstore.Migrate(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.Get(&n, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('scorix_grant', 'scorix_resource_parent')`); err != nil || n != 0 {
		t.Fatalf("identity migrations made %d authz tables, %v", n, err)
	}
	if err := local.Migrate(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := db.Get(&n, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN ('scorix_grant', 'scorix_resource_parent')`); err != nil || n != 2 {
		t.Fatalf("authz migrations made %d tables, %v", n, err)
	}
	if err := local.Migrate(ctx, db, "mysql"); err == nil {
		t.Fatal("an unknown dialect migrated")
	}
}

var viewerRoles = []authz.Role{{Name: "viewer", Permissions: []string{"read"}}}

func TestOnPostgresTheOldGrantTableIsAdoptedOnlyUnderTheMigrationLock(t *testing.T) {
	ctx := context.Background()
	db := rawDB(t, "postgres")
	if err := sqlstore.Migrate(ctx, db, "postgres"); err != nil {
		t.Fatal(err)
	}
	execAll(t, db, legacyGrantTables)
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	const migrationLock = 0x73636f72697a
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- local.Migrate(ctx, db, "postgres") }()
	time.Sleep(500 * time.Millisecond)
	var columns int
	if err := db.Get(&columns, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'scorix_grant' AND column_name = 'expires_at'`); err != nil {
		t.Fatal(err)
	}
	if columns != 0 {
		t.Fatal("the old grant table was altered while another replica held the migration lock")
	}
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrationLock); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the migration never took the lock once it was free")
	}
	if err := db.Get(&columns, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'scorix_grant' AND column_name = 'expires_at'`); err != nil || columns != 1 {
		t.Fatalf("after the lock: expires_at columns %d, %v", columns, err)
	}
}
