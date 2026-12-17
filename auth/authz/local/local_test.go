package local_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/auth/internal/dbtest"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/kernel"
)

type backend struct {
	name string
	open func(t *testing.T, roles []authz.Role) (*local.Engine, local.Stores)
}

func migrated(t *testing.T, driver, dsn, dialect string) *sqlx.DB {
	t.Helper()
	if driver == "sqlite" {
		dsn = dbtest.SQLite(dsn)
	}
	db, err := sqlx.Connect(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlstore.Migrate(context.Background(), db, dialect); err != nil {
		t.Fatal(err)
	}
	if err := local.Migrate(context.Background(), db, dialect); err != nil {
		t.Fatal(err)
	}
	return db
}

func sqlStores(db *sqlx.DB) local.Stores {
	teams := sqlstore.NewTeams(db)
	return local.Stores{Users: sqlstore.NewUsers(db), Teams: teams, Bindings: teams, Relations: local.NewSQLRelations(db)}
}

func backends() []backend {
	out := []backend{
		{"memory", func(_ *testing.T, roles []authz.Role) (*local.Engine, local.Stores) { return local.NewMemory(roles) }},
		{"sqlite", func(t *testing.T, roles []authz.Role) (*local.Engine, local.Stores) {
			db := migrated(t, "sqlite", filepath.Join(t.TempDir(), "app.dat"), "sqlite")
			return local.NewSQL(roles, db, sqlStores(db)), sqlStores(db)
		}},
	}
	if dsn := os.Getenv("SCORIX_TEST_POSTGRES_DSN"); dsn != "" {
		out = append(out, backend{"postgres", func(t *testing.T, roles []authz.Role) (*local.Engine, local.Stores) {
			db := migrated(t, "pgx", dbtest.Postgres(t, dsn), "postgres")
			return local.NewSQL(roles, db, sqlStores(db)), sqlStores(db)
		}})
	}
	return out
}

func TestTheSharedModelHolds(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine {
				e, _ := b.open(t, m.Roles)
				ctx := context.Background()
				for _, tu := range m.Tuples {
					if err := e.Grant(ctx, tu); err != nil {
						t.Fatal(err)
					}
				}
				for _, p := range m.Parents {
					if err := e.SetParent(ctx, p.Child, p.Parent); err != nil {
						t.Fatal(err)
					}
				}
				return e
			})
		})
	}
}

func TestAParentLinkSetThroughTheHierarchyReachesTheChild(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			authztest.RunHierarchy(t, func(t *testing.T, m authztest.Model) authz.Engine {
				e, _ := b.open(t, m.Roles)
				ctx := context.Background()
				for _, tu := range m.Tuples {
					if err := e.Grant(ctx, tu); err != nil {
						t.Fatal(err)
					}
				}
				for _, p := range m.Parents {
					if err := e.SetParent(ctx, p.Child, p.Parent); err != nil {
						t.Fatal(err)
					}
				}
				return e
			})
		})
	}
}

var roles = []authz.Role{
	{Name: "viewer", Permissions: []string{"doc.read"}},
	{Name: "editor", Permissions: []string{"doc.read", "doc.write"}},
	{Name: "root"},
}

func user(id string) authz.Entity { return authz.Entity{Type: "user", ID: id} }

func doc(id string) authz.Entity { return authz.Entity{Type: "doc", ID: id} }

func folder(id string) authz.Entity { return authz.Entity{Type: "folder", ID: id} }

type world struct {
	e *local.Engine
	s local.Stores
	a *authz.Authorizer
}

func build(t *testing.T, b backend) world {
	t.Helper()
	ctx := context.Background()
	e, s := b.open(t, roles)
	for _, login := range []string{"global", "teamer", "direct", "parented", "deep", "toodeep", "teamgrant", "star", "starparent", "root", "disabled", "nobody"} {
		u := identity.User{ID: login, Login: login, Kind: identity.Person, Stamp: "s", Disabled: login == "disabled", Created: time.Unix(1, 0), Updated: time.Unix(1, 0)}
		if err := s.Users.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	for _, team := range []identity.Team{{ID: "T", Name: "editors", Source: identity.TeamManual}, {ID: "R", Name: "d1-editors", Source: identity.TeamManual}} {
		if err := s.Teams.CreateTeam(ctx, team); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range [][2]string{{"T", "teamer"}, {"R", "teamgrant"}} {
		if err := s.Teams.AddMember(ctx, m[0], m[1], identity.TeamManual); err != nil {
			t.Fatal(err)
		}
	}
	team := func(id string) authz.Entity { return authz.Entity{Type: "team", ID: id} }
	for _, tu := range []authz.Tuple{
		{Subject: user("global"), Relation: "viewer"},
		{Subject: team("T"), Relation: "editor"},
		{Subject: user("direct"), Relation: "editor", Resource: doc("d1")},
		{Subject: user("parented"), Relation: "viewer", Resource: folder("f1")},
		{Subject: user("deep"), Relation: "viewer", Resource: folder("L4")},
		{Subject: user("toodeep"), Relation: "viewer", Resource: folder("L5")},
		{Subject: team("R"), Relation: "editor", Resource: doc("d1")},
		{Subject: user("star"), Relation: "viewer", Resource: doc(local.Any)},
		{Subject: user("starparent"), Relation: "viewer", Resource: folder(local.Any)},
		{Subject: user("root"), Relation: "root"},
		{Subject: user("disabled"), Relation: "editor"},
	} {
		if err := e.Grant(ctx, tu); err != nil {
			t.Fatal(err)
		}
	}
	for _, edge := range [][2]authz.Entity{
		{doc("d2"), folder("f1")},
		{doc("d5"), folder("L1")}, {folder("L1"), folder("L2")}, {folder("L2"), folder("L3")}, {folder("L3"), folder("L4")}, {folder("L4"), folder("L5")},
	} {
		if err := e.SetParent(ctx, edge[0], edge[1]); err != nil {
			t.Fatal(err)
		}
	}
	return world{e, s, authz.New(e, authz.Options{Superuser: "root", Subject: e.Subject, CacheTTL: -1})}
}

func TestEveryRowOfTheDecisionTable(t *testing.T) {
	rows := []struct {
		rule       string
		who        string
		action     string
		on         authz.Entity
		engine     bool
		authorizer bool
	}{
		{"a role bound everywhere grants its permission on anything", "global", "doc.read", doc("d9"), true, true},
		{"a role bound everywhere grants its permission with no resource", "global", "doc.read", authz.Entity{}, true, true},
		{"a role grants only the permissions it declares", "global", "doc.write", doc("d9"), false, false},
		{"an unknown permission is held by no one", "global", "doc.delete", doc("d9"), false, false},
		{"a role bound to a team reaches its members", "teamer", "doc.write", doc("d9"), true, true},
		{"a grant on a resource holds there", "direct", "doc.write", doc("d1"), true, true},
		{"a grant on a resource holds nowhere else", "direct", "doc.write", doc("d2"), false, false},
		{"a grant on a resource does not hold with no resource", "direct", "doc.read", authz.Entity{}, false, false},
		{"a grant on a parent reaches its child", "parented", "doc.read", doc("d2"), true, true},
		{"a grant on a parent gives only its role's permissions", "parented", "doc.write", doc("d2"), false, false},
		{"a grant on a parent does not reach another resource", "parented", "doc.read", doc("d1"), false, false},
		{"a grant reaches down four levels", "deep", "doc.read", doc("d5"), true, true},
		{"a grant does not reach down five levels", "toodeep", "doc.read", doc("d5"), false, false},
		{"a grant to a team on a resource reaches its members", "teamgrant", "doc.write", doc("d1"), true, true},
		{"a grant on star holds on every resource of the type", "star", "doc.read", doc("anything"), true, true},
		{"a grant on star does not reach another type", "star", "doc.read", folder("f1"), false, false},
		{"a grant on star of a parent type reaches the children", "starparent", "doc.read", doc("d2"), true, true},
		{"a grant on star of a parent type does not reach an orphan", "starparent", "doc.read", doc("d1"), false, false},
		{"the superuser passes the authorizer though no role grants it", "root", "doc.write", doc("d1"), false, true},
		{"a disabled user is denied though a role is bound", "disabled", "doc.read", doc("d1"), false, false},
		{"a user with nothing is denied", "nobody", "doc.read", doc("d1"), false, false},
		{"a user unknown to the store is denied", "ghost", "doc.read", doc("d1"), false, false},
	}
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			w := build(t, b)
			ctx := context.Background()
			for _, r := range rows {
				d, err := w.e.Check(ctx, authz.Request{Subject: user(r.who), Action: r.action, Resource: r.on})
				if err != nil || d.Allow != r.engine {
					t.Errorf("%s: engine allow %v (%s) %v, want %v", r.rule, d.Allow, d.Reason, err, r.engine)
				}
				err = w.a.AllowOn(ctx, kernel.Principal{Kind: kernel.User, ID: r.who}, r.action, kernel.Resource{Type: r.on.Type, ID: r.on.ID})
				if (err == nil) != r.authorizer {
					t.Errorf("%s: authorizer %v, want allow %v", r.rule, err, r.authorizer)
				}
			}
			anon, err := w.e.Check(ctx, authz.Request{Subject: authz.Entity{Type: "anonymous"}, Action: "doc.read", Resource: doc("d1")})
			if err != nil || anon.Allow {
				t.Errorf("an anonymous caller was allowed: %+v %v", anon, err)
			}
		})
	}
}

func TestAPlanNarrowsToWhatTheDecisionTableAllows(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			w := build(t, b)
			ctx := context.Background()
			for who, want := range map[string]kernel.Filter{
				"global":     {Kind: kernel.FilterAlways},
				"star":       {Kind: kernel.FilterAlways},
				"direct":     {Kind: kernel.FilterIDs, IDs: []string{"d1"}},
				"parented":   {Kind: kernel.FilterIDs, IDs: []string{"d2"}},
				"deep":       {Kind: kernel.FilterIDs, IDs: []string{"d5"}},
				"toodeep":    {Kind: kernel.FilterNever},
				"teamgrant":  {Kind: kernel.FilterIDs, IDs: []string{"d1"}},
				"starparent": {Kind: kernel.FilterIDs, IDs: []string{"d2", "d5"}},
				"disabled":   {Kind: kernel.FilterNever},
				"nobody":     {Kind: kernel.FilterNever},
			} {
				got, err := w.e.Plan(ctx, user(who), "doc.read", "doc")
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("%s: plan %+v %v, want %+v", who, got, err, want)
				}
			}
			f, err := w.a.PlanFor(ctx, kernel.Principal{Kind: kernel.User, ID: "root"}, "doc.write", "doc")
			if err != nil || f.Kind != kernel.FilterAlways {
				t.Errorf("superuser plan = %+v %v", f, err)
			}
			if _, _, err := w.e.List(ctx, user("global"), "doc.read", "doc", authz.Page{}); !errors.Is(err, local.ErrEverything) {
				t.Errorf("List for a global role = %v, want ErrEverything", err)
			}
		})
	}
}

func TestAClaimTeamGivesItsRolesOnlyWhileTheClaimSaysSo(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			w := build(t, b)
			ctx := context.Background()
			if err := w.s.Teams.SyncClaimTeams(ctx, "nobody", identity.ClaimGroups{Issuer: "https://idp.example", Groups: []string{"ops"}}); err != nil {
				t.Fatal(err)
			}
			ops, err := w.s.Teams.TeamByName(ctx, "ops")
			if err != nil {
				t.Fatal(err)
			}
			if err := w.e.Grant(ctx, authz.Tuple{Subject: authz.Entity{Type: "team", ID: ops.ID}, Relation: "editor"}); err != nil {
				t.Fatal(err)
			}
			write := authz.Request{Subject: user("nobody"), Action: "doc.write", Resource: doc("d1")}
			if d, err := w.e.Check(ctx, write); err != nil || !d.Allow {
				t.Fatalf("claim member: %+v %v", d, err)
			}
			props, err := w.e.Subject(identity.WithGroups(ctx, []string{"ops"}), kernel.Principal{Kind: kernel.User, ID: "nobody"})
			if err != nil || !reflect.DeepEqual(props["roles"], []string{"editor"}) || !reflect.DeepEqual(props["teams"], []string{"ops"}) || !reflect.DeepEqual(props["groups"], []string{"ops"}) {
				t.Fatalf("subject = %+v %v", props, err)
			}
			if err := w.s.Teams.SyncClaimTeams(ctx, "nobody", identity.ClaimGroups{Issuer: "https://idp.example"}); err != nil {
				t.Fatal(err)
			}
			if d, err := w.e.Check(ctx, write); err != nil || d.Allow {
				t.Fatalf("after the claim dropped the team: %+v %v", d, err)
			}
		})
	}
}

func TestADisabledUserHoldsNoRolesInItsSubject(t *testing.T) {
	w := build(t, backends()[0])
	props, err := w.e.Subject(context.Background(), kernel.Principal{Kind: kernel.User, ID: "disabled"})
	if err != nil || props["roles"] != nil {
		t.Fatalf("subject = %+v %v", props, err)
	}
}

func TestTheWriterRefusesWhatTheTablesCannotHold(t *testing.T) {
	e, _ := local.NewMemory(roles)
	ctx := context.Background()
	for name, tu := range map[string]authz.Tuple{
		"undeclared role":     {Subject: user("ana"), Relation: "owner", Resource: doc("d1")},
		"service subject":     {Subject: authz.Entity{Type: "service", ID: "ci"}, Relation: "viewer"},
		"no subject id":       {Subject: authz.Entity{Type: "user"}, Relation: "viewer"},
		"resource with no id": {Subject: user("ana"), Relation: "viewer", Resource: authz.Entity{Type: "doc"}},
	} {
		if err := e.Grant(ctx, tu); err == nil {
			t.Errorf("%s: Grant took %+v", name, tu)
		}
	}
}

func TestTuplesPageThroughGrantsInOrder(t *testing.T) {
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			e, _ := b.open(t, roles)
			ctx := kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.User, ID: "admin"})
			for _, id := range []string{"d3", "d1", "d2"} {
				if err := e.Grant(ctx, authz.Tuple{Subject: user("ana"), Relation: "viewer", Resource: doc(id)}); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.Grant(ctx, authz.Tuple{Subject: user("bo"), Relation: "viewer", Resource: doc("d1")}); err != nil {
				t.Fatal(err)
			}
			var got []string
			token := ""
			for range 5 {
				page, next, err := e.Tuples(ctx, authz.TupleQuery{Subject: user("ana"), Page: authz.Page{Token: token, Limit: 2}})
				if err != nil {
					t.Fatal(err)
				}
				for _, tu := range page {
					got = append(got, tu.Resource.ID)
				}
				if token = next; token == "" {
					break
				}
			}
			if want := []string{"d1", "d2", "d3"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("pages = %v, want %v", got, want)
			}
			if _, _, err := e.Tuples(ctx, authz.TupleQuery{Page: authz.Page{Token: "%%%"}}); !errors.Is(err, local.ErrBadCursor) {
				t.Fatalf("a forged cursor: %v", err)
			}
		})
	}
}
