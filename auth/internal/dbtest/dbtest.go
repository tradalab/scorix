package dbtest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity/sqlstore"
)

var templates sync.Map

// Postgres is the DSN of a new database on the server at dsn, dropped after the test. It copies
// one template per test binary that holds every scorix migration, so no test runs them again.
func Postgres(t testing.TB, dsn string) string {
	t.Helper()
	made, _ := templates.LoadOrStore(dsn, sync.OnceValues(func() (string, error) { return template(dsn) }))
	from, err := made.(func() (string, error))()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sqlx.Connect("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "scorix_test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(`CREATE DATABASE ` + name + ` TEMPLATE ` + from); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`); err != nil {
			t.Errorf("drop the test database %s: %v", name, err)
		}
		_ = admin.Close()
	})
	own, err := within(dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	return own
}

func within(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	q := u.Query()
	q.Set("synchronous_commit", "off")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func template(dsn string) (string, error) {
	binary := strings.TrimSuffix(filepath.Base(os.Args[0]), ".test")
	name := "scorix_template_" + strings.ReplaceAll(strings.ToLower(binary), "-", "_")
	admin, err := sqlx.Connect("pgx", dsn)
	if err != nil {
		return "", err
	}
	defer func() { _ = admin.Close() }()
	for _, stmt := range []string{`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`, `CREATE DATABASE ` + name} {
		if _, err := admin.Exec(stmt); err != nil {
			return "", err
		}
	}
	own, err := within(dsn, name)
	if err != nil {
		return "", err
	}
	db, err := sqlx.Connect("pgx", own)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	return name, sqlstore.Migrate(context.Background(), db, "postgres")
}

// SQLite is a SQLite DSN that never waits for the disk, which a test does not need.
func SQLite(dsn string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "_pragma=synchronous(0)"
}
