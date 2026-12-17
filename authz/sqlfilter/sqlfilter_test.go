package sqlfilter

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/tradalab/scorix/kernel"
)

var cols = map[string]string{"id": "c.id", "owner": "c.owner", "kind": "c.kind", "size": "c.size"}

func eq(attr string, v any) kernel.Cond { return kernel.Cond{Op: kernel.CondEq, Attr: attr, Value: v} }

func cond(c kernel.Cond) kernel.Filter { return kernel.Filter{Kind: kernel.FilterCond, Cond: &c} }

func TestEachFilterKindBecomesAClauseWithBoundArguments(t *testing.T) {
	for name, c := range map[string]struct {
		f        kernel.Filter
		sqlite   string
		postgres string
		args     []any
	}{
		"always":    {kernel.Filter{Kind: kernel.FilterAlways}, "1 = 1", "1 = 1", nil},
		"check":     {kernel.Filter{Kind: kernel.FilterCheck}, "1 = 1", "1 = 1", nil},
		"never":     {kernel.Filter{Kind: kernel.FilterNever}, "1 = 0", "1 = 0", nil},
		"ids":       {kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"a", "b"}}, "c.id IN (?, ?)", "c.id IN ($1, $2)", []any{"a", "b"}},
		"no ids":    {kernel.Filter{Kind: kernel.FilterIDs}, "1 = 0", "1 = 0", nil},
		"eq":        {cond(eq("owner", "ana")), "c.owner = ?", "c.owner = $1", []any{"ana"}},
		"ne":        {cond(kernel.Cond{Op: kernel.CondNe, Attr: "size", Value: 3}), "c.size <> ?", "c.size <> $1", []any{3}},
		"eq null":   {cond(eq("owner", nil)), "c.owner IS NULL", "c.owner IS NULL", nil},
		"ne null":   {cond(kernel.Cond{Op: kernel.CondNe, Attr: "owner"}), "c.owner IS NOT NULL", "c.owner IS NOT NULL", nil},
		"in":        {cond(kernel.Cond{Op: kernel.CondIn, Attr: "kind", Values: []any{"pg", "redis"}}), "c.kind IN (?, ?)", "c.kind IN ($1, $2)", []any{"pg", "redis"}},
		"empty in":  {cond(kernel.Cond{Op: kernel.CondIn, Attr: "kind"}), "1 = 0", "1 = 0", nil},
		"empty and": {cond(kernel.Cond{Op: kernel.CondAnd}), "1 = 1", "1 = 1", nil},
		"empty or":  {cond(kernel.Cond{Op: kernel.CondOr}), "1 = 0", "1 = 0", nil},
		"tree": {
			cond(kernel.Cond{Op: kernel.CondOr, Args: []kernel.Cond{
				eq("owner", "ana"),
				{Op: kernel.CondAnd, Args: []kernel.Cond{eq("kind", "pg"), {Op: kernel.CondNot, Args: []kernel.Cond{eq("size", 0)}}}},
			}}),
			"(c.owner = ? OR (c.kind = ? AND NOT (c.size = ?)))",
			"(c.owner = $1 OR (c.kind = $2 AND NOT (c.size = $3)))",
			[]any{"ana", "pg", 0},
		},
	} {
		for dialect, want := range map[string]string{"sqlite": c.sqlite, "postgres": c.postgres} {
			got, args, err := Where(c.f, cols, dialect)
			if err != nil || got != want || !reflect.DeepEqual(args, c.args) {
				t.Errorf("%s %s: %q %v %v, want %q %v", name, dialect, got, args, err, want, c.args)
			}
		}
	}
}

func TestWhatCannotBeTranslatedIsAnError(t *testing.T) {
	for name, f := range map[string]kernel.Filter{
		"unknown attr":       cond(eq("password", "x")),
		"unknown attr in in": cond(kernel.Cond{Op: kernel.CondIn, Attr: "secret", Values: []any{"x"}}),
		"unknown nested":     cond(kernel.Cond{Op: kernel.CondAnd, Args: []kernel.Cond{eq("owner", "ana"), eq("nope", 1)}}),
		"not of two":         cond(kernel.Cond{Op: kernel.CondNot, Args: []kernel.Cond{eq("owner", "a"), eq("owner", "b")}}),
		"unknown op":         cond(kernel.Cond{Op: "like", Attr: "owner", Value: "%"}),
		"slice value":        cond(eq("owner", []string{"a"})),
		"map in value":       cond(kernel.Cond{Op: kernel.CondIn, Attr: "owner", Values: []any{map[string]int{}}}),
		"null in value":      cond(kernel.Cond{Op: kernel.CondIn, Attr: "owner", Values: []any{nil}}),
		"cond without cond":  {Kind: kernel.FilterCond},
		"unknown kind":       {Kind: "maybe"},
		"ids without column": {Kind: kernel.FilterIDs, IDs: []string{"a"}},
	} {
		c := cols
		if name == "ids without column" {
			c = map[string]string{"owner": "owner"}
		}
		if got, args, err := Where(f, c, "sqlite"); err == nil {
			t.Errorf("%s: %q %v, want an error", name, got, args)
		}
	}
	if _, _, err := Where(kernel.Filter{Kind: kernel.FilterAlways}, cols, "mysql"); err == nil {
		t.Error("an unknown dialect was taken")
	}
	deep := eq("owner", "a")
	for range maxDepth + 2 {
		deep = kernel.Cond{Op: kernel.CondNot, Args: []kernel.Cond{deep}}
	}
	if _, _, err := Where(cond(deep), cols, "sqlite"); err == nil {
		t.Error("a condition nested past the limit was taken")
	}
}

func TestTheClauseSelectsWhatTheFilterSays(t *testing.T) {
	db, err := sqlx.Connect("sqlite", filepath.Join(t.TempDir(), "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.MustExec(`CREATE TABLE conn (id TEXT, owner TEXT, kind TEXT, size INTEGER)`)
	db.MustExec(`INSERT INTO conn VALUES ('a', 'ana', 'pg', 1), ('b', 'bo', 'redis', 0), ('c', 'ana', 'redis', 2), ('d', NULL, 'pg', 0)`)
	for name, c := range map[string]struct {
		f    kernel.Filter
		want []string
	}{
		"ids":      {kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"a", "c", "zz"}}, []string{"a", "c"}},
		"never":    {kernel.Filter{Kind: kernel.FilterNever}, nil},
		"always":   {kernel.Filter{Kind: kernel.FilterAlways}, []string{"a", "b", "c", "d"}},
		"owner or": {cond(kernel.Cond{Op: kernel.CondOr, Args: []kernel.Cond{eq("owner", "bo"), eq("kind", "pg")}}), []string{"a", "b", "d"}},
		"not":      {cond(kernel.Cond{Op: kernel.CondNot, Args: []kernel.Cond{eq("kind", "pg")}}), []string{"b", "c"}},
		"in and":   {cond(kernel.Cond{Op: kernel.CondAnd, Args: []kernel.Cond{{Op: kernel.CondIn, Attr: "owner", Values: []any{"ana", "bo"}}, {Op: kernel.CondNe, Attr: "size", Value: 0}}}), []string{"a", "c"}},
		"no owner": {cond(eq("owner", nil)), []string{"d"}},
	} {
		where, args, err := Where(c.f, map[string]string{"id": "id", "owner": "owner", "kind": "kind", "size": "size"}, "sqlite")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		if err := db.Select(&got, `SELECT id FROM conn WHERE `+where+` ORDER BY id`, args...); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: rows %v, want %v", name, got, c.want)
		}
	}
}

const marker = "USERVAL:"

func build(data []byte, attrs []string, depth int) (kernel.Cond, []byte) {
	if len(data) == 0 {
		return eq("owner", marker), nil
	}
	op, data := data[0]%7, data[1:]
	take := func() string {
		n := 0
		if len(data) > 0 {
			n, data = int(data[0])%8, data[1:]
		}
		n = min(n, len(data))
		s := string(data[:n])
		data = data[n:]
		return s
	}
	attr := attrs[int(op)%len(attrs)]
	if op == 6 {
		attr = take()
	}
	switch {
	case depth > 40:
		return eq(attr, marker+take()), data
	case op == 0:
		return eq(attr, marker+take()), data
	case op == 1:
		return kernel.Cond{Op: kernel.CondNe, Attr: attr, Value: marker + take()}, data
	case op == 2:
		return kernel.Cond{Op: kernel.CondIn, Attr: attr, Values: []any{marker + take(), marker + take()}}, data
	case op == 3, op == 4:
		var args []kernel.Cond
		for range 2 {
			var c kernel.Cond
			c, data = build(data, attrs, depth+1)
			args = append(args, c)
		}
		return kernel.Cond{Op: map[byte]kernel.CondOp{3: kernel.CondAnd, 4: kernel.CondOr}[op], Args: args}, data
	case op == 5:
		c, rest := build(data, attrs, depth+1)
		return kernel.Cond{Op: kernel.CondNot, Args: []kernel.Cond{c}}, rest
	}
	return kernel.Cond{Op: kernel.CondOp(take()), Attr: attr, Value: marker + take()}, data
}

func FuzzWhereNeverPanicsNorInlinesAValue(f *testing.F) {
	f.Add([]byte{3, 0, 2, 'a', 'b', 1, 1, 'x'})
	f.Add([]byte{6, 4, 'o', 'w', 'n', 'r', 0})
	f.Add([]byte{5, 5, 5, 2, 3, 'x', 'y', 'z'})
	f.Add([]byte("'; DROP TABLE conn; --"))
	f.Fuzz(func(t *testing.T, data []byte) {
		c, _ := build(data, []string{"owner", "kind", "id", "size"}, 0)
		for _, dialect := range []string{"sqlite", "postgres"} {
			where, args, err := Where(cond(c), cols, dialect)
			if err != nil {
				continue
			}
			if strings.Contains(where, marker) {
				t.Fatalf("a value reached the SQL: %q", where)
			}
			marks := strings.Count(where, "?")
			if dialect == "postgres" {
				marks = strings.Count(where, "$")
			}
			if marks != len(args) {
				t.Fatalf("%d placeholders for %d args in %q", marks, len(args), where)
			}
			for _, col := range strings.FieldsFunc(where, func(r rune) bool { return strings.ContainsRune(" ()=<>,", r) }) {
				switch {
				case col == "?", strings.HasPrefix(col, "$"), col == "1", col == "0", col == "AND", col == "OR", col == "NOT", col == "IN", col == "IS", col == "NULL":
				case col == "c.id", col == "c.owner", col == "c.kind", col == "c.size":
				default:
					t.Fatalf("unexpected token %q in %q", col, where)
				}
			}
		}
	})
}

func TestWhereFromNumbersPostgresPlaceholdersAfterTheCallersOwn(t *testing.T) {
	f := cond(kernel.Cond{Op: kernel.CondOr, Args: []kernel.Cond{
		{Op: kernel.CondEq, Attr: "owner", Value: "ana"},
		{Op: kernel.CondIn, Attr: "id", Values: []any{"a", "b"}},
	}})
	cols := map[string]string{"owner": "owner_id", "id": "id"}
	where, args, err := WhereFrom(f, cols, "postgres", 3)
	if err != nil || where != "(owner_id = $3 OR id IN ($4, $5))" || len(args) != 3 {
		t.Fatalf("WhereFrom = %q %v %v", where, args, err)
	}
	if where, _, err := WhereFrom(f, cols, "sqlite", 3); err != nil || where != "(owner_id = ? OR id IN (?, ?))" {
		t.Fatalf("WhereFrom on sqlite = %q %v", where, err)
	}
	if plain, _, _ := Where(f, cols, "postgres"); plain != "(owner_id = $1 OR id IN ($2, $3))" {
		t.Fatalf("Where = %q, want it to start at $1", plain)
	}
	if _, _, err := WhereFrom(f, cols, "postgres", 0); err == nil {
		t.Fatal("WhereFrom at $0 did not fail")
	}
}
