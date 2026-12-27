package validate

import (
	"math"
	"strings"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/idl/scorixpb"
)

func broken(rules Rules, v any) string {
	r := &report{}
	r.single("f", rules, v)
	var names []string
	for _, x := range r.found {
		names = append(names, x.Rule)
	}
	return strings.Join(names, " ")
}

func TestAFormatTakesWhatItNamesAndNothingElse(t *testing.T) {
	for f, c := range map[scorixpb.Format]struct{ good, bad []string }{
		UUID:     {[]string{"0190b2e4-7c1a-7000-8000-00000000000A"}, []string{"0190b2e47c1a70008000000000000000", "{0190b2e4-7c1a-7000-8000-00000000000a}", "0190b2e4-7c1a-7000-8000-00000000000a\n"}},
		Email:    {[]string{"a.b+c@example.com"}, []string{"a", "A <a@example.com>", "a@", " a@example.com", "a@example.com, b@example.com"}},
		URI:      {[]string{"urn:isbn:1", "https://a.vn/x", "mailto:a@b"}, []string{"/x", "a b", "https://a.vn/%zz"}},
		HTTPURL:  {[]string{"http://a", "HTTPS://a.vn:8443/x?y#z", "http://[::1]/"}, []string{"javascript:alert(1)", "ftp://a", "https:///x", "https://:80/", "https:a.vn", "//a.vn"}},
		Date:     {[]string{"2028-02-29"}, []string{"2026-02-29", "2026-1-2", "2026-01-02T00:00:00Z"}},
		DateTime: {[]string{"2026-01-02T03:04:05Z", "2026-01-02T03:04:05.5+07:00"}, []string{"2026-01-02", "2026-01-02 03:04:05Z", "2026-01-02T03:04:05"}},
	} {
		for _, s := range c.good {
			if got := broken(Rules{Format: f}, s); got != "" {
				t.Errorf("%s refuses %q", f, s)
			}
		}
		for _, s := range c.bad {
			if got := broken(Rules{Format: f}, s); got != "format" {
				t.Errorf("%s takes %q", f, s)
			}
		}
	}
	if len(formats) != len(scorixpb.Format_name)-1 {
		t.Error("a format in the proto has no check")
	}
}

func TestABoundHoldsAtTheEdgesOfItsType(t *testing.T) {
	for _, c := range []struct {
		name  string
		rules Rules
		v     any
		want  string
	}{
		{"int at min", Rules{Min: Bound(-3)}, int64(-3), ""},
		{"int under min", Rules{Min: Bound(-3)}, int64(-4), "min"},
		{"smallest int", Rules{Min: Bound(0)}, int64(math.MinInt64), "min"},
		{"largest int", Rules{Max: Bound(1 << 53)}, int64(1<<53 + 1), "max"},
		{"uint above every negative bound", Rules{Min: Bound(-1)}, uint64(0), ""},
		{"uint never under a negative max", Rules{Max: Bound(-1)}, uint64(0), "max"},
		{"largest uint", Rules{Max: Bound(10)}, uint64(math.MaxUint64), "max"},
		{"NaN is in no range", Rules{Min: Bound(0)}, math.NaN(), "min"},
		{"NaN is under no maximum", Rules{Max: Bound(0)}, math.NaN(), "max"},
		{"infinity", Rules{Max: Bound(1e300)}, math.Inf(1), "max"},
		{"unicode counts characters", Rules{MaxLen: 4}, "Đứcđ", ""},
		{"bytes count bytes", Rules{MaxLen: 4}, []byte("Đức"), "max_len"},
	} {
		if got := broken(c.rules, c.v); got != c.want {
			t.Errorf("%s: broke %q, want %q", c.name, got, c.want)
		}
	}
}

func TestARefusalStopsAtTwentyAndNeverRepeatsTheValue(t *testing.T) {
	r := &report{}
	for range 100 {
		r.text("token", Rules{MaxLen: 3, Pattern: "^x$", OneOf: []string{"x"}, Format: UUID}, "hunter2")
	}
	err := r.err()
	if len(Violations(err)) != 20 || fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("%d violations, code %s", len(Violations(err)), fault.CodeOf(err))
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("the refusal repeats the value: %v", err)
	}
}

type node struct {
	Name string  `json:"name"`
	Next *node   `json:"next"`
	All  []*node `json:"all"`
}

func (node) FieldRules() map[string]Rules { return map[string]Rules{"name": {Required: true}} }

func TestAStructThatNamesItselfIsWalkedToItsEnd(t *testing.T) {
	v := Violations(Struct(&node{Name: "a", Next: &node{All: []*node{{Name: "b"}, {}, nil}}}))
	var got []string
	for _, x := range v {
		got = append(got, x.Field)
	}
	if strings.Join(got, " ") != "next.name next.all[1].name" {
		t.Fatalf("broken fields %v", got)
	}
	if err := Struct((*node)(nil)); err != nil {
		t.Fatal(err)
	}
	if err := Struct(nil); err != nil {
		t.Fatal(err)
	}
}
