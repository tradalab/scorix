package kernel

import (
	"fmt"
	"math"
	"reflect"
	"slices"
)

type Verdict int

const (
	Denied Verdict = iota
	Allowed
	NeedsCheck
)

const maxCondDepth = 32

// Match judges in memory one resource with id and attributes attrs, where attrs["id"] defaults
// to id. FilterCheck is NeedsCheck: call Can per item. A Cond on an attribute attrs lacks, or an
// unknown kind or op, is Denied with an error.
func (f Filter) Match(id string, attrs map[string]any) (Verdict, error) {
	switch f.Kind {
	case FilterAlways:
		return Allowed, nil
	case FilterNever:
		return Denied, nil
	case FilterIDs:
		if slices.Contains(f.IDs, id) {
			return Allowed, nil
		}
		return Denied, nil
	case FilterCheck:
		return NeedsCheck, nil
	case FilterCond:
		if f.Cond == nil {
			return Denied, fmt.Errorf("kernel: a cond filter carries no condition")
		}
		ok, err := f.Cond.match(id, attrs, 0)
		if err != nil || !ok {
			return Denied, err
		}
		return Allowed, nil
	}
	return Denied, fmt.Errorf("kernel: filter kind %q is not known", f.Kind)
}

func (c Cond) attr(id string, attrs map[string]any) (any, error) {
	if v, ok := attrs[c.Attr]; ok {
		return v, nil
	}
	if c.Attr == "id" {
		return id, nil
	}
	return nil, fmt.Errorf("kernel: the resource has no attribute %q to judge", c.Attr)
}

func (c Cond) match(id string, attrs map[string]any, depth int) (bool, error) {
	if depth > maxCondDepth {
		return false, fmt.Errorf("kernel: a condition nested deeper than %d", maxCondDepth)
	}
	switch c.Op {
	case CondEq, CondNe:
		v, err := c.attr(id, attrs)
		if err != nil {
			return false, err
		}
		if c.Value == nil || v == nil {
			return (c.Value == nil) == (v == nil) == (c.Op == CondEq), nil
		}
		return sameValue(v, c.Value) == (c.Op == CondEq), nil
	case CondIn:
		v, err := c.attr(id, attrs)
		if err != nil || v == nil {
			return false, err
		}
		return slices.ContainsFunc(c.Values, func(w any) bool { return w != nil && sameValue(v, w) }), nil
	case CondAnd, CondOr:
		for _, arg := range c.Args {
			ok, err := arg.match(id, attrs, depth+1)
			if err != nil {
				return false, err
			}
			if ok == (c.Op == CondOr) {
				return ok, nil
			}
		}
		return c.Op == CondAnd, nil
	case CondNot:
		if len(c.Args) != 1 {
			return false, fmt.Errorf("kernel: not takes one condition, got %d", len(c.Args))
		}
		ok, err := c.Args[0].match(id, attrs, depth+1)
		return !ok && err == nil, err
	}
	return false, fmt.Errorf("kernel: condition op %q is not known", c.Op)
}

func sameValue(a, b any) bool {
	x, y := reflect.ValueOf(a), reflect.ValueOf(b)
	kx, ky := numberKind(x), numberKind(y)
	if kx != notNumber || ky != notNumber {
		return kx != notNumber && ky != notNumber && sameNumber(x, kx, y, ky)
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

type numKind int

const (
	notNumber numKind = iota
	signed
	unsigned
	floating
)

func numberKind(r reflect.Value) numKind {
	switch r.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return signed
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return unsigned
	case reflect.Float32, reflect.Float64:
		return floating
	}
	return notNumber
}

func sameNumber(x reflect.Value, kx numKind, y reflect.Value, ky numKind) bool {
	switch {
	case kx == floating && ky == floating:
		return x.Float() == y.Float()
	case kx == floating:
		return integralEqual(x.Float(), y, ky)
	case ky == floating:
		return integralEqual(y.Float(), x, kx)
	case kx == signed && ky == signed:
		return x.Int() == y.Int()
	case kx == unsigned && ky == unsigned:
		return x.Uint() == y.Uint()
	case kx == signed:
		return x.Int() >= 0 && uint64(x.Int()) == y.Uint()
	default:
		return y.Int() >= 0 && uint64(y.Int()) == x.Uint()
	}
}

func integralEqual(f float64, r reflect.Value, k numKind) bool {
	if f != math.Trunc(f) {
		return false
	}
	if k == signed {
		return f >= math.MinInt64 && f < -math.MinInt64 && int64(f) == r.Int()
	}
	return f >= 0 && f < math.MaxUint64 && uint64(f) == r.Uint()
}
