package kernel

import (
	"math"
	"testing"
)

func TestFilterMatchJudgesEachKindInMemoryAndLeavesCheckToTheCaller(t *testing.T) {
	attrs := map[string]any{"owner": "ana", "tier": 2, "group": nil}
	cases := []struct {
		name string
		f    Filter
		id   string
		want Verdict
	}{
		{"always", Filter{Kind: FilterAlways}, "a", Allowed},
		{"never", Filter{Kind: FilterNever}, "a", Denied},
		{"ids hit", Filter{Kind: FilterIDs, IDs: []string{"a", "b"}}, "b", Allowed},
		{"ids miss", Filter{Kind: FilterIDs, IDs: []string{"a"}}, "c", Denied},
		{"check", Filter{Kind: FilterCheck}, "a", NeedsCheck},
		{"eq on id", Filter{Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "id", Value: "a"}}, "a", Allowed},
		{"ne on id", Filter{Kind: FilterCond, Cond: &Cond{Op: CondNe, Attr: "id", Value: "a"}}, "a", Denied},
		{"eq int against float", Filter{Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "tier", Value: 2.0}}, "a", Allowed},
		{"eq string against int", Filter{Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "tier", Value: "2"}}, "a", Denied},
		{"eq nil", Filter{Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "group", Value: nil}}, "a", Allowed},
		{"ne nil", Filter{Kind: FilterCond, Cond: &Cond{Op: CondNe, Attr: "owner", Value: nil}}, "a", Allowed},
		{"in", Filter{Kind: FilterCond, Cond: &Cond{Op: CondIn, Attr: "owner", Values: []any{"bo", "ana"}}}, "a", Allowed},
		{"in nil attr", Filter{Kind: FilterCond, Cond: &Cond{Op: CondIn, Attr: "group", Values: []any{nil}}}, "a", Denied},
		{"and", Filter{Kind: FilterCond, Cond: &Cond{Op: CondAnd, Args: []Cond{
			{Op: CondEq, Attr: "owner", Value: "ana"}, {Op: CondEq, Attr: "tier", Value: 3},
		}}}, "a", Denied},
		{"or", Filter{Kind: FilterCond, Cond: &Cond{Op: CondOr, Args: []Cond{
			{Op: CondEq, Attr: "owner", Value: "bo"}, {Op: CondEq, Attr: "tier", Value: 2},
		}}}, "a", Allowed},
		{"empty and", Filter{Kind: FilterCond, Cond: &Cond{Op: CondAnd}}, "a", Allowed},
		{"empty or", Filter{Kind: FilterCond, Cond: &Cond{Op: CondOr}}, "a", Denied},
		{"not", Filter{Kind: FilterCond, Cond: &Cond{Op: CondNot, Args: []Cond{{Op: CondEq, Attr: "owner", Value: "bo"}}}}, "a", Allowed},
	}
	for _, c := range cases {
		got, err := c.f.Match(c.id, attrs)
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestFilterMatchDeniesWithAnErrorWhatItCannotJudge(t *testing.T) {
	deep := Cond{Op: CondEq, Attr: "id", Value: "a"}
	for range maxCondDepth + 2 {
		deep = Cond{Op: CondNot, Args: []Cond{deep}}
	}
	for name, f := range map[string]Filter{
		"missing attribute": {Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "owner", Value: "ana"}},
		"nil cond":          {Kind: FilterCond},
		"unknown op":        {Kind: FilterCond, Cond: &Cond{Op: "gt", Attr: "id", Value: "a"}},
		"unknown kind":      {Kind: "maybe"},
		"not with two":      {Kind: FilterCond, Cond: &Cond{Op: CondNot, Args: []Cond{{Op: CondAnd}, {Op: CondAnd}}}},
		"too deep":          {Kind: FilterCond, Cond: &deep},
		"error under or":    {Kind: FilterCond, Cond: &Cond{Op: CondOr, Args: []Cond{{Op: CondEq, Attr: "x", Value: 1}}}},
	} {
		got, err := f.Match("a", nil)
		if err == nil || got != Denied {
			t.Errorf("%s: got %v, %v; want Denied with an error", name, got, err)
		}
	}
}

func TestFilterMatchComparesIntegersExactlyAndUsesFloatOnlyForAFloat(t *testing.T) {
	big := int64(1) << 53
	cases := []struct {
		name  string
		attr  any
		value any
		want  Verdict
	}{
		{"int64 past float precision", big + 1, big, Denied},
		{"uint64 past float precision", uint64(big) + 1, uint64(big), Denied},
		{"int64 against uint64", big + 1, uint64(big) + 1, Allowed},
		{"negative against uint64", int64(-1), uint64(1<<64 - 1), Denied},
		{"int against float", 2, 2.0, Allowed},
		{"int against fraction", 2, 2.5, Denied},
	}
	for _, c := range cases {
		f := Filter{Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "n", Value: c.value}}
		got, err := f.Match("a", map[string]any{"n": c.attr})
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestFilterMatchComparesAnIntegerWithAFloatOnlyWhenTheFloatIsAnIntegerInRange(t *testing.T) {
	big := int64(1) << 53
	cases := []struct {
		name  string
		attr  any
		value any
		want  Verdict
	}{
		{"int64 past float precision against its rounded float", big + 1, float64(big), Denied},
		{"uint64 past float precision against its rounded float", uint64(big) + 1, float64(big), Denied},
		{"max int64 against 2^63", int64(math.MaxInt64), float64(1 << 63), Denied},
		{"max uint64 against 2^64", uint64(math.MaxUint64), float64(1 << 64), Denied},
		{"exact integral float", big, float64(big), Allowed},
		{"uint against a negative float", uint64(3), -3.0, Denied},
	}
	for _, c := range cases {
		f := Filter{Kind: FilterCond, Cond: &Cond{Op: CondEq, Attr: "n", Value: c.value}}
		got, err := f.Match("a", map[string]any{"n": c.attr})
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}
