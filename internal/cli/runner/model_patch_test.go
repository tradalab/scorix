package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tradalab/scorix/internal/cli/runner/dialect"
)

// stubSvcGo mirrors what the proto generator emits before scorix:model
// markers exist - patch flow should inject markers + populate them.
const stubSvcGo = `package svc

import (
	"context"
	"example.com/app/internal/config"
)

type ServiceContext struct {
	Cfg *config.Config
}

func NewServiceContext(cfg *config.Config) *ServiceContext {
	return &ServiceContext{
		Cfg: cfg,
	}
}
`

func writeStub(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPatchServiceContext_FreshProject(t *testing.T) {
	root := t.TempDir()
	svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
	writeStub(t, svcPath, stubSvcGo)

	tables := []sqlTable{
		{Name: "user", GoName: "User", TableName: "user"},
		{Name: "post", GoName: "Post", TableName: "post"},
	}
	if _, err := patchServiceContext(root, "example.com/app", tables, "example.com/app/etc", "etc", "", "", dialect.SQLite{}); err != nil {
		t.Fatalf("patch: %v", err)
	}

	got, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(got)

	mustContain(t, out,
		`scorixsqlx "github.com/tradalab/scorix/module/sqlx"`,
		`"github.com/jmoiron/sqlx"`,
		`_ "modernc.org/sqlite"`,
		`"example.com/app/internal/model"`,
		`"example.com/app/etc"`,
		`UserModel model.UserModel`,
		`PostModel model.PostModel`,
		`sqlxMod := scorixsqlx.New(scorixsqlx.WithSchema(etc.SchemaSQL), scorixsqlx.WithDriver("sqlite"))`,
		`sqlxMod.RegisterDriver("sqlite",`,
		`a.Module(sqlxMod)`,
		`UserModel: model.NewUserModel(sqlxMod.Conn),`,
		`PostModel: model.NewPostModel(sqlxMod.Conn),`,
	)
	// Runtime config is no longer hardcoded - the module self-defaults and reads
	// modules.sqlx / SCORIX_MODULE_SQLX_DSN at runtime (single source, no drift).
	mustNotContain(t, out, `a.SetModuleConfig("sqlx"`, "scorix/auth", "UseAuth", "provider.New")
}

const authGoMod = "module example.com/app\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/tradalab/scorix v0.0.0\n\tgithub.com/tradalab/scorix/auth v0.0.0\n)\n"

func TestPatchServiceContext_WiresAuthOnlyWhenGoModRequiresIt(t *testing.T) {
	tables := []sqlTable{{Name: "user", GoName: "User", TableName: "user"}}
	for name, c := range map[string]struct {
		gomod string
		wired bool
	}{
		"no go.mod":              {"", false},
		"scorix alone":           {"module example.com/app\n\ngo 1.27.0\n\nrequire github.com/tradalab/scorix v0.0.0\n", false},
		"scorix/auth required":   {authGoMod, true},
		"scorix/auth in comment": {"module example.com/app\n\n// github.com/tradalab/scorix/auth\nrequire github.com/tradalab/scorix v0.0.0\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
			writeStub(t, svcPath, stubSvcGo)
			if c.gomod != "" {
				writeStub(t, filepath.Join(root, "go.mod"), c.gomod)
			}
			if _, err := patchServiceContext(root, "example.com/app", tables, "example.com/app/etc", "etc", "", "", dialect.SQLite{}); err != nil {
				t.Fatalf("patch: %v", err)
			}
			got, _ := os.ReadFile(svcPath)
			wiring := []string{
				`"github.com/tradalab/scorix/auth"`,
				`"github.com/tradalab/scorix/auth/identity/sqlstore/provider"`,
				`a.UseAuth(auth.New(auth.Options{Store: provider.New(sqlxMod.SQL, "sqlite")}))`,
			}
			if c.wired {
				mustContain(t, string(got), wiring...)
			} else {
				mustNotContain(t, string(got), wiring...)
			}
			again, err := patchServiceContext(root, "example.com/app", tables, "example.com/app/etc", "etc", "", "", dialect.SQLite{})
			if err != nil || again {
				t.Fatalf("a second run rewrote the file (%v), so --check would never settle", err)
			}
		})
	}
}

func TestPatchServiceContext_LeavesAHandWiredAuthAlone(t *testing.T) {
	root := t.TempDir()
	writeStub(t, filepath.Join(root, "go.mod"), authGoMod)
	svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
	writeStub(t, svcPath, `package svc

import (
	"example.com/app/internal/config"
	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth"
	"github.com/tradalab/scorix/auth/identity/sqlstore/provider"
)

type ServiceContext struct {
	Cfg *config.Config
}

func NewServiceContext(a *app.App, ao auth.Options) *ServiceContext {
	ao.Store = provider.New(nil, "sqlite")
	a.UseAuth(auth.New(ao))
	return &ServiceContext{}
}
`)
	tables := []sqlTable{{Name: "user", GoName: "User", TableName: "user"}}
	if _, err := patchServiceContext(root, "example.com/app", tables, "example.com/app/etc", "etc", "", "", dialect.SQLite{}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	got, _ := os.ReadFile(svcPath)
	if n := strings.Count(string(got), "a.UseAuth("); n != 1 {
		t.Fatalf("the app wires its own auth, yet the file calls UseAuth %d times:\n%s", n, got)
	}
	if n := strings.Count(string(got), `"github.com/tradalab/scorix/auth"`); n != 1 {
		t.Fatalf("the auth import appears %d times:\n%s", n, got)
	}
}

func TestPatchServiceContext_EmptyTables(t *testing.T) {
	root := t.TempDir()
	svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
	writeStub(t, svcPath, stubSvcGo)

	if _, err := patchServiceContext(root, "example.com/app", nil, "example.com/app/etc", "etc", "", "", dialect.SQLite{}); err != nil {
		t.Fatalf("patch: %v", err)
	}

	got, _ := os.ReadFile(svcPath)
	out := string(got)

	mustNotContain(t, out,
		"sqlxMod",
		`"github.com/tradalab/scorix/module/sqlx"`,
		"model.New",
	)
	// Markers must remain so the next non-empty regen can fill them.
	mustContain(t, out,
		"scorix:model:imports:start",
		"scorix:model:imports:end",
	)
}

// An app with installs in the field cannot replay schema.sql: it never adds a
// column to a table that already exists. Declaring model.migrations swaps the
// generated wiring to goose, so such an app stops having to hand-edit the zone.
func TestPatchServiceContext_MigrationsInsteadOfSchema(t *testing.T) {
	root := t.TempDir()
	svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
	writeStub(t, svcPath, stubSvcGo)

	tables := []sqlTable{{Name: "user", GoName: "User", TableName: "user"}}
	if _, err := patchServiceContext(root, "loom", tables,
		"loom/etc", "etc", "loom/internal/migration", "migration", dialect.SQLite{}); err != nil {
		t.Fatalf("patch: %v", err)
	}

	out, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, string(out),
		`sqlxMod := scorixsqlx.New(scorixsqlx.WithMigrations(migration.FS, migration.Dir), scorixsqlx.WithDriver("sqlite"))`,
		`"loom/internal/migration"`,
		`UserModel: model.NewUserModel(sqlxMod.Conn),`,
	)
	// The two options are mutually exclusive - goose's version table fights
	// schema.sql's CREATE TABLE IF NOT EXISTS - so importing etc as well would
	// leave it unused and the file would not compile.
	mustNotContain(t, string(out), `WithSchema`, `"loom/etc"`)
}

// The driver the wiring registers and the package that registers it both follow
// model.dialect. Hardcoding sqlite meant a project declaring postgres got SQL
// with $1 placeholders and a connection opened against the wrong driver.
func TestPatchServiceContext_DriverFollowsDialect(t *testing.T) {
	cases := []struct {
		dialect      dialect.Dialect
		wantDriver   string
		wantImport   string
		unwantDriver string
	}{
		{dialect.SQLite{}, `RegisterDriver("sqlite"`, `_ "modernc.org/sqlite"`, `RegisterDriver("pgx"`},
		{dialect.MySQL{}, `RegisterDriver("mysql"`, `_ "github.com/go-sql-driver/mysql"`, `_ "modernc.org/sqlite"`},
		{dialect.Postgres{}, `RegisterDriver("pgx"`, `_ "github.com/jackc/pgx/v5/stdlib"`, `_ "modernc.org/sqlite"`},
	}
	for _, c := range cases {
		t.Run(c.dialect.Name(), func(t *testing.T) {
			root := t.TempDir()
			svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
			writeStub(t, svcPath, stubSvcGo)

			tables := []sqlTable{{Name: "user", GoName: "User", TableName: "user"}}
			if _, err := patchServiceContext(root, "example.com/app", tables,
				"example.com/app/etc", "etc", "", "", c.dialect); err != nil {
				t.Fatalf("patch: %v", err)
			}
			out, err := os.ReadFile(svcPath)
			if err != nil {
				t.Fatal(err)
			}
			mustContain(t, string(out), c.wantDriver, c.wantImport)
			mustNotContain(t, string(out), c.unwantDriver)
		})
	}
}
