// Package sqlfilter turns a kernel.Filter into a SQL WHERE clause whose every value is a
// bound argument, for a handler that reads what an authz plan lets the caller see.
package sqlfilter

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/tradalab/scorix/kernel"
)

const maxDepth = 32

// Where is f as a WHERE clause and its arguments. cols maps an attribute to its column, and
// "id" to the id column; an attribute missing from cols is an error. dialect is "sqlite",
// "sqlite3", "postgres" or "pgx". A check filter reads every row: the gate checks each after.
func Where(f kernel.Filter, cols map[string]string, dialect string) (string, []any, error) {
	return WhereFrom(f, cols, dialect, 1)
}

// WhereFrom is Where whose first Postgres placeholder is $firstArg, for a clause that follows
// firstArg-1 arguments of the caller's own; SQLite's ? needs no number. firstArg must be 1 or more.
func WhereFrom(f kernel.Filter, cols map[string]string, dialect string, firstArg int) (string, []any, error) {
	if firstArg < 1 {
		return "", nil, fmt.Errorf("sqlfilter: the first argument is $%d; placeholders start at $1", firstArg)
	}
	w := &writer{cols: cols, first: firstArg}
	switch dialect {
	case "sqlite", "sqlite3":
	case "postgres", "pgx":
		w.numbered = true
	default:
		return "", nil, fmt.Errorf("sqlfilter: dialect %q is not sqlite or postgres", dialect)
	}
	switch f.Kind {
	case kernel.FilterAlways, kernel.FilterCheck:
		return "1 = 1", nil, nil
	case kernel.FilterNever:
		return "1 = 0", nil, nil
	case kernel.FilterIDs:
		col, err := w.column("id")
		if err != nil {
			return "", nil, err
		}
		vals := make([]any, len(f.IDs))
		for i, id := range f.IDs {
			vals[i] = id
		}
		return w.in(col, vals), w.args, nil
	case kernel.FilterCond:
		if f.Cond == nil {
			return "", nil, fmt.Errorf("sqlfilter: a cond filter without a condition")
		}
		var b strings.Builder
		if err := w.cond(&b, *f.Cond, 0); err != nil {
			return "", nil, err
		}
		return b.String(), w.args, nil
	}
	return "", nil, fmt.Errorf("sqlfilter: filter kind %q is not known", f.Kind)
}

type writer struct {
	cols     map[string]string
	numbered bool
	first    int
	args     []any
}

func (w *writer) column(attr string) (string, error) {
	col, ok := w.cols[attr]
	if !ok || col == "" {
		return "", fmt.Errorf("sqlfilter: attribute %q has no column", attr)
	}
	return col, nil
}

func (w *writer) bind(v any) string {
	w.args = append(w.args, v)
	if w.numbered {
		return "$" + strconv.Itoa(w.first+len(w.args)-1)
	}
	return "?"
}

func (w *writer) in(col string, vals []any) string {
	if len(vals) == 0 {
		return "1 = 0"
	}
	marks := make([]string, len(vals))
	for i, v := range vals {
		marks[i] = w.bind(v)
	}
	return col + " IN (" + strings.Join(marks, ", ") + ")"
}

func scalar(v any) bool {
	if v == nil {
		return true
	}
	switch reflect.TypeOf(v).Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

func (w *writer) cond(b *strings.Builder, c kernel.Cond, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("sqlfilter: a condition nested deeper than %d", maxDepth)
	}
	switch c.Op {
	case kernel.CondEq, kernel.CondNe:
		col, err := w.column(c.Attr)
		if err != nil {
			return err
		}
		if !scalar(c.Value) {
			return fmt.Errorf("sqlfilter: %s on %q compares a %T, not a scalar", c.Op, c.Attr, c.Value)
		}
		switch {
		case c.Value == nil && c.Op == kernel.CondEq:
			b.WriteString(col + " IS NULL")
		case c.Value == nil:
			b.WriteString(col + " IS NOT NULL")
		case c.Op == kernel.CondEq:
			b.WriteString(col + " = " + w.bind(c.Value))
		default:
			b.WriteString(col + " <> " + w.bind(c.Value))
		}
		return nil
	case kernel.CondIn:
		col, err := w.column(c.Attr)
		if err != nil {
			return err
		}
		for _, v := range c.Values {
			if v == nil || !scalar(v) {
				return fmt.Errorf("sqlfilter: in on %q lists a %T, not a scalar", c.Attr, v)
			}
		}
		b.WriteString(w.in(col, c.Values))
		return nil
	case kernel.CondAnd, kernel.CondOr:
		if len(c.Args) == 0 {
			b.WriteString(map[kernel.CondOp]string{kernel.CondAnd: "1 = 1", kernel.CondOr: "1 = 0"}[c.Op])
			return nil
		}
		join := map[kernel.CondOp]string{kernel.CondAnd: " AND ", kernel.CondOr: " OR "}[c.Op]
		b.WriteString("(")
		for i, arg := range c.Args {
			if i > 0 {
				b.WriteString(join)
			}
			if err := w.cond(b, arg, depth+1); err != nil {
				return err
			}
		}
		b.WriteString(")")
		return nil
	case kernel.CondNot:
		if len(c.Args) != 1 {
			return fmt.Errorf("sqlfilter: not takes one condition, got %d", len(c.Args))
		}
		b.WriteString("NOT (")
		if err := w.cond(b, c.Args[0], depth+1); err != nil {
			return err
		}
		b.WriteString(")")
		return nil
	}
	return fmt.Errorf("sqlfilter: condition op %q is not known", c.Op)
}
