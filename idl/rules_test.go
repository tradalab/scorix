package idl

import (
	"fmt"
	"strings"
	"testing"
)

func ruledProto(field string) string {
	return "syntax = \"proto3\";\npackage acme;\nimport \"scorix/v1/annotations.proto\";\nenum Color { NONE = 0; RED = 1; }\nmessage Empty {}\nmessage Req { " + field + " }\nservice S { rpc Do (Req) returns (Empty); }\n"
}

func TestARuleThatCannotHoldForItsFieldIsRefused(t *testing.T) {
	for field, want := range map[string]string{
		`int32 n = 1 [(scorix.v1.field) = { required: true }];`:                      "declare it optional",
		`bool b = 1 [(scorix.v1.field) = { required: true }];`:                       "declare it optional",
		`int32 n = 1 [(scorix.v1.field) = { max_len: 3 }];`:                          "has a text rule but is a int32",
		`string s = 1 [(scorix.v1.field) = { max: 3 }];`:                             "use min_len and max_len",
		`string s = 1 [(scorix.v1.field) = { max_items: 3 }];`:                       "not repeated or a map",
		`map<string, string> m = 1 [(scorix.v1.field) = { max_len: 3 }];`:            "takes only required, min_items and max_items",
		`bytes b = 1 [(scorix.v1.field) = { pattern: "x" }];`:                        "is bytes",
		`string s = 1 [(scorix.v1.field) = { pattern: "(?=x)" }];`:                   "not RE2",
		`string s = 1 [(scorix.v1.field) = { min_len: 4 max_len: 3 }];`:              "no value passes",
		`string s = 1 [(scorix.v1.field) = { max_len: -1 }];`:                        "negative",
		`string s = 1 [(scorix.v1.field) = { one_of: ["a", ""] }];`:                  "empty string in one_of",
		`int32 n = 1 [(scorix.v1.field) = { max: 1.5 }];`:                            "whole number",
		`int64 n = 1 [(scorix.v1.field) = { max: 9007199254740994 }];`:               "2^53",
		`uint32 n = 1 [(scorix.v1.field) = { min: -1 }];`:                            "never below 0",
		`double n = 1 [(scorix.v1.field) = { max: inf }];`:                           "finite",
		`Empty e = 1 [(scorix.v1.field) = { max_len: 1 }];`:                          "has a text rule but is a message",
		`repeated string s = 1 [(scorix.v1.field) = { min_items: 3 max_items: 2 }];`: "no value passes",
	} {
		refused(t, field, ruledProto(field), want)
	}
}

func TestEveryRuleIsRead(t *testing.T) {
	f, err := Parse("app.proto", ruledProto(`string s = 1 [(scorix.v1.field) = { required: true min_len: 1 max_len: 9 pattern: "^a" format: EMAIL one_of: ["a@b", "a@c"] }];
  optional int64 n = 2 [(scorix.v1.field) = { required: true min: -3 max: 0 }]; repeated int32 l = 3 [(scorix.v1.field) = { min_items: 1 max_items: 2 min: 1 }];
  Color c = 4 [(scorix.v1.field) = { required: true }]; Empty e = 5 [(scorix.v1.field) = { required: true }];`))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range f.Messages {
		for _, fl := range m.Fields {
			if fl.Rules.Zero() {
				t.Errorf("%s.%s lost its rules", m.Name, fl.Name)
			}
			if fl.Name == "n" && (fl.Rules.Max == nil || *fl.Rules.Max != 0 || *fl.Rules.Min != -3) {
				t.Errorf("a bound of 0 reads as %+v", fl.Rules)
			}
		}
	}
}

func TestARuleNothingWouldCheckIsRefused(t *testing.T) {
	refused(t, "a reply", strings.Replace(ruledProto(`string s = 1;`), "message Empty {}", `message Empty { string x = 1 [(scorix.v1.field) = { max_len: 3 }]; }`, 1), "no caller sends Empty")
	refused(t, "an outbound event", strings.Replace(ruledProto(`string s = 1 [(scorix.v1.field) = { max_len: 3 }];`), "returns (Empty);", `returns (Empty) { option (scorix.v1.event) = { direction: OUT }; }`, 1), "no caller sends Req")
}

func TestTighteningARuleBreaksCallersAndLooseningItDoesNot(t *testing.T) {
	field := func(rules string) string {
		if rules == "" {
			return ruledProto(`string s = 1; string t = 2;`)
		}
		return ruledProto(`string s = 1 [(scorix.v1.field) = { ` + rules + ` }]; string t = 2;`)
	}
	for _, c := range []struct {
		before, after string
		want          string
	}{
		{``, `required: true`, "is required now"},
		{``, `max_len: 5`, "at most 5"},
		{`max_len: 5`, `max_len: 4`, "at most 4"},
		{`max_len: 4`, `max_len: 5`, ""},
		{`max_len: 4`, ``, ""},
		{`min_len: 1`, `min_len: 2`, "at least 2"},
		{`pattern: "^a"`, `pattern: "^b"`, "must match ^b"},
		{`format: UUID`, `format: EMAIL`, "format EMAIL"},
		{`one_of: ["a"]`, `one_of: ["a", "b"]`, ""},
		{`one_of: ["a", "b"]`, `one_of: ["a"]`, "must be one of [a]"},
	} {
		changes, err := Breaking("app.proto", field(c.before), field(c.after))
		if err != nil {
			t.Fatal(err)
		}
		if c.want == "" {
			if len(changes) > 0 {
				t.Errorf("%q to %q broke %v", c.before, c.after, changes)
			}
			continue
		}
		if len(changes) != 1 || changes[0].Level != Contract || !strings.Contains(changes[0].What, c.want) {
			t.Errorf("%q to %q: %v, want %q", c.before, c.after, changes, c.want)
		}
	}
	added, err := Breaking("app.proto", ruledProto(`string s = 1;`), ruledProto(`string s = 1; string t = 2 [(scorix.v1.field) = { required: true max_len: 3 }];`))
	if err != nil || len(added) != 1 || !strings.Contains(added[0].What, "field t is required now") {
		t.Errorf("a new required field: %v, %v", added, err)
	}
}

func TestANumberWhoseZeroIsOutOfBoundsMustBeSent(t *testing.T) {
	for _, c := range []struct {
		before, after string
		want          string
	}{
		{``, `int32 n = 2 [(scorix.v1.field) = { min: 1 }];`, "field n is required now"},
		{``, `int32 n = 2 [(scorix.v1.field) = { max: -1 }];`, "field n is required now"},
		{``, `int32 n = 2 [(scorix.v1.field) = { min: 0 }];`, ""},
		{``, `optional int32 n = 2 [(scorix.v1.field) = { min: 1 }];`, ""},
		{``, `repeated int32 n = 2 [(scorix.v1.field) = { min: 1 }];`, ""},
	} {
		changes, err := Breaking("app.proto", ruledProto(`string s = 1; `+c.before), ruledProto(`string s = 1; `+c.after))
		if err != nil {
			t.Fatal(err)
		}
		if c.want == "" && len(changes) > 0 || c.want != "" && (len(changes) != 1 || !strings.Contains(changes[0].What, c.want)) {
			t.Errorf("adding %q: %v, want %q", c.after, changes, c.want)
		}
	}
	changes, err := Breaking("app.proto", ruledProto(`optional int32 n = 1 [(scorix.v1.field) = { min: 1 }];`), ruledProto(`int32 n = 1 [(scorix.v1.field) = { min: 1 }];`))
	if err != nil || !strings.Contains(fmt.Sprint(changes), "field n is required now") {
		t.Errorf("dropping optional: %v, %v", changes, err)
	}
}
