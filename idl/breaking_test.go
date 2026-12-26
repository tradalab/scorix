package idl

import (
	"strings"
	"testing"
)

const breakHead = `syntax = "proto3";
package acme.v1;
import "scorix/v1/annotations.proto";
message Empty {}
`

const breakBase = breakHead + `message Req {
  string id = 1;
  int32 count = 2;
  string agent = 3 [(scorix.v1.field) = { header: "User-Agent" }];
  bytes blob = 4;
  sint32 delta = 5;
  Empty inner = 6;
  int32 page_size = 7;
  string page_token = 8;
  repeated string words = 11;
  string token = 12;
}
message Page {
  repeated Empty items = 1;
  string next_page_token = 2;
}
service Links {
  rpc GetLink (Req) returns (Empty) { option (scorix.v1.http) = { get: "/v1/links/{id}" anonymous: true }; }
  rpc SaveLink (Req) returns (Empty) { option (scorix.v1.http) = { post: "/v1/links" body: "*" }; option (scorix.v1.rpc) = { effect: IDEMPOTENT permission: "links.write" replay: true }; }
  rpc ListLinks (Req) returns (Page) { option (scorix.v1.list) = { default_page_size: 10 max_page_size: 50 order: "created_at desc, id desc" }; }
  // Find a link.
  // @mcp
  rpc FindLink (Req) returns (Empty);
  // Count links.
  // @cli
  rpc CountLinks (Req) returns (Empty);
  rpc Upload (stream Req) returns (Empty);
  rpc Peek (Note) returns (Empty);
  rpc Typed (Req) returns (Empty) { option (scorix.v1.event) = { direction: IN }; }
  rpc Archive (Req) returns (Empty) { option (scorix.v1.cli) = { arg: "id" rest: "words" secret: "token" }; }
  rpc AllLinks (Req) returns (Page);
}
message Note {
  string by = 1;
}
`

func breaks(t *testing.T, after string) []Change {
	t.Helper()
	changes, err := Breaking("app.proto", breakBase, after)
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

func edit(t *testing.T, from, to string) string {
	t.Helper()
	if !strings.Contains(breakBase, from) {
		t.Fatalf("the base proto has no %q", from)
	}
	return strings.Replace(breakBase, from, to, 1)
}

func TestTheSameContractBreaksNothing(t *testing.T) {
	if c := breaks(t, breakBase); len(c) != 0 {
		t.Fatalf("an unchanged proto broke %v", c)
	}
}

func TestWhatACallerCannotNoticeBreaksNothing(t *testing.T) {
	for name, after := range map[string]string{
		"new field":          edit(t, "  string page_token = 8;\n", "  string page_token = 8;\n  string note = 9;\n"),
		"new rpc":            edit(t, "service Links {\n", "service Links {\n  rpc Ping (Empty) returns (Empty);\n"),
		"new message":        breakBase + "message Unused { string x = 1; }\n",
		"safer effect":       edit(t, "  rpc FindLink (Req) returns (Empty);", "  rpc FindLink (Req) returns (Empty) { option (scorix.v1.rpc) = { effect: IDEMPOTENT }; }"),
		"same permission":    edit(t, `{ effect: IDEMPOTENT permission: "links.write" replay: true }`, `{ replay: true permission: "links.write" effect: IDEMPOTENT }`),
		"anonymous added":    edit(t, `{ post: "/v1/links" body: "*" }`, `{ post: "/v1/links" body: "*" anonymous: true }`),
		"param renamed":      strings.Replace(edit(t, `"/v1/links/{id}"`, `"/v1/links/{key}"`), "  string id = 1;\n", "  string id = 1;\n  string key = 10;\n", 1),
		"permission dropped": edit(t, ` permission: "links.write"`, ""),
		"anonymous moved":    edit(t, `get: "/v1/links/{id}" anonymous: true }; }`, `get: "/v1/links/{id}" }; option (scorix.v1.rpc) = { anonymous: true }; }`),
		"agent widened":      edit(t, "  rpc AllLinks (Req) returns (Page);", "  rpc AllLinks (Req) returns (Page) { option (scorix.v1.rpc) = { agent: AGENT_ALLOW }; }"),
		"header dropped from a type no rpc reads": breakBase + "message Memo { string by = 1 [(scorix.v1.field) = { header: \"X-By\" }]; }\n",
		"header for a new route":                  strings.Replace(edit(t, "  rpc Peek (Note) returns (Empty);", `  rpc Peek (Note) returns (Empty) { option (scorix.v1.http) = { get: "/v1/peek" }; }`), "  string by = 1;", `  string by = 1 [(scorix.v1.field) = { header: "X-By" }];`, 1),
		"bigger page":                             edit(t, "max_page_size: 50", "max_page_size: 100"),
		"comment":                                 edit(t, "// Find a link.", "// Find one link by its id."),
	} {
		if c := breaks(t, after); len(c) != 0 {
			t.Errorf("%s broke %v", name, c)
		}
	}
}

func TestEachBreakIsReportedAtTheLevelThatFirstNoticesIt(t *testing.T) {
	for name, c := range map[string]struct {
		after string
		level Level
		want  string
	}{
		"package":                    {strings.Replace(breakBase, "package acme.v1;", "package acme.v2;", 1), Wire, "package acme.v1 is acme.v2 now"},
		"service removed":            {strings.Replace(breakBase, "service Links {", "service Links2 {", 1), Wire, "service Links was removed"},
		"rpc removed":                {edit(t, "  rpc FindLink (Req) returns (Empty);\n", ""), Wire, "rpc Links.FindLink was removed"},
		"request type":               {edit(t, "rpc FindLink (Req)", "rpc FindLink (Empty)"), Wire, "takes Empty, was Req"},
		"response type":              {edit(t, "rpc FindLink (Req) returns (Empty)", "rpc FindLink (Req) returns (Page)"), Wire, "returns Page, was Empty"},
		"stream":                     {edit(t, "rpc FindLink (Req) returns (Empty)", "rpc FindLink (Req) returns (stream Empty)"), Wire, "streams its response now"},
		"field dropped":              {edit(t, "  int32 count = 2;\n", ""), Wire, "field 2 (count) was removed without reserving 2"},
		"field type":                 {edit(t, "  int32 count = 2;", "  string count = 2;"), Wire, "field 2 (count) is string, was int32"},
		"field message type":         {edit(t, "  Empty inner = 6;", "  Page inner = 6;"), Wire, "field 6 (inner) is Page, was Empty"},
		"zigzag":                     {edit(t, "  sint32 delta = 5;", "  int32 delta = 5;"), Wire, "field 5 (delta) is int32, was sint32"},
		"repeated":                   {edit(t, "  int32 count = 2;", "  repeated int32 count = 2;"), Wire, "field 2 (count) is repeated now"},
		"field reserved":             {edit(t, "  int32 count = 2;\n", "  reserved 2;\n"), JSON, "field 2 (count) was removed"},
		"field renamed":              {edit(t, "  int32 count = 2;", "  int32 total = 2;"), JSON, "field 2 was renamed count to total"},
		"json name":                  {edit(t, "  int32 count = 2;", `  int32 count = 2 [json_name = "n"];`), JSON, "field 2 (count) is n in JSON, was count"},
		"widened int":                {edit(t, "  int32 count = 2;", "  int64 count = 2;"), JSON, "field 2 (count) is int64, was int32"},
		"optional added":             {edit(t, "  int32 count = 2;", "  optional int32 count = 2;"), JSON, "field 2 (count) is optional now, so unset it is null"},
		"optional message added":     {edit(t, "  Empty inner = 6;", "  optional Empty inner = 6;"), JSON, "field 6 (inner) is optional now, so unset it is null"},
		"bytes to string":            {edit(t, "  bytes blob = 4;", "  string blob = 4;"), JSON, "field 4 (blob) is string, was bytes"},
		"route removed":              {edit(t, ` { option (scorix.v1.http) = { get: "/v1/links/{id}" anonymous: true }; }`, ";"), Contract, "REST route GET /v1/links/{id} was removed"},
		"route moved":                {edit(t, `get: "/v1/links/{id}"`, `get: "/v1/link/{id}"`), Contract, "REST route GET /v1/links/{id} is GET /v1/link/{id} now"},
		"route method":               {edit(t, `post: "/v1/links"`, `put: "/v1/links"`), Contract, "REST route POST /v1/links is PUT /v1/links now"},
		"body":                       {edit(t, `post: "/v1/links" body: "*"`, `post: "/v1/links"`), Contract, "reads the query now, was the body"},
		"anonymous":                  {edit(t, `get: "/v1/links/{id}" anonymous: true`, `get: "/v1/links/{id}"`), Contract, "needs a signed-in caller now"},
		"header":                     {edit(t, `string agent = 3 [(scorix.v1.field) = { header: "User-Agent" }];`, "string agent = 3;"), Contract, "field agent no longer comes from header User-Agent"},
		"riskier effect":             {edit(t, "effect: IDEMPOTENT ", "effect: MUTATING "), Contract, "is MUTATING now, was IDEMPOTENT"},
		"named effect lost":          {edit(t, `anonymous: true }; }`, `anonymous: true }; option (scorix.v1.rpc) = { effect: MUTATING }; }`), Contract, "is MUTATING now, was READONLY"},
		"permission added":           {edit(t, "  rpc FindLink (Req) returns (Empty);", `  rpc FindLink (Req) returns (Empty) { option (scorix.v1.rpc) = { permission: "links.read" }; }`), Contract, "needs permission links.read now"},
		"permission changed":         {edit(t, `permission: "links.write"`, `permission: "links.admin"`), Contract, "needs permission links.admin now, was links.write"},
		"replay dropped":             {edit(t, " replay: true", ""), Contract, "no longer replays a retry that carries its Idempotency-Key"},
		"audit dropped":              {edit(t, " replay: true", " replay: true audit: false"), Contract, "is no longer audited"},
		"paging dropped":             {edit(t, ` { option (scorix.v1.list) = { default_page_size: 10 max_page_size: 50 order: "created_at desc, id desc" }; }`, ";"), Contract, "no longer pages"},
		"order":                      {edit(t, `order: "created_at desc, id desc"`, `order: "created_at asc, id asc"`), Contract, "orders by created_at asc, id asc now, was created_at desc, id desc"},
		"cli dropped":                {edit(t, "  // @cli\n", ""), Contract, "is no longer a CLI command"},
		"client stream":              {edit(t, "rpc Upload (stream Req)", "rpc Upload (Req)"), Wire, "no longer streams its request"},
		"header moved out of a body": {edit(t, "  string id = 1;", `  string id = 1 [(scorix.v1.field) = { header: "X-Id" }];`), Contract, "rpc Links.SaveLink field id comes from header X-Id now"},
		"header added":               {edit(t, "  string id = 1;", `  string id = 1 [(scorix.v1.field) = { header: "X-Id" }];`), Contract, "field id comes from header X-Id now"},
		"header moved":               {edit(t, `header: "User-Agent"`, `header: "X-Agent"`), Contract, "field agent comes from header X-Agent now, was User-Agent"},
		"event direction":            {edit(t, "direction: IN", "direction: OUT"), Contract, "rpc Links.Typed is an out event now, was in"},
		"event dropped":              {edit(t, " { option (scorix.v1.event) = { direction: IN }; }", ";"), Contract, "rpc Links.Typed is no longer an event"},
		"event added":                {edit(t, "  rpc FindLink (Req) returns (Empty);", "  rpc FindLink (Req) returns (Empty) { option (scorix.v1.event) = {}; }"), Contract, "rpc Links.FindLink is an out event now, was a call"},
		"cli arg":                    {edit(t, `arg: "id"`, `arg: "agent"`), Contract, "rpc Links.Archive takes field agent as its CLI argument now, was id"},
		"cli rest":                   {edit(t, ` rest: "words"`, ""), Contract, "rpc Links.Archive takes no field as the words after -- now, was words"},
		"cli secret":                 {edit(t, `secret: "token"`, `secret: "agent"`), Contract, "rpc Links.Archive takes field agent as its secret from stdin now, was token"},
		"paging added":               {edit(t, "  rpc AllLinks (Req) returns (Page);", `  rpc AllLinks (Req) returns (Page) { option (scorix.v1.list) = { default_page_size: 10 max_page_size: 50 order: "id" }; }`), Contract, "rpc Links.AllLinks pages now"},
		"smaller page":               {edit(t, "max_page_size: 50", "max_page_size: 20"), Contract, "rpc Links.ListLinks returns at most 20 rows a page now, was 50"},
		"renamed same shape":         {strings.NewReplacer("rpc Peek (Note)", "rpc Peek (Memo)", "message Note {", "message Memo {").Replace(breakBase), JSON, "rpc Links.Peek takes Memo, was Note"},
		"renamed other kind":         {strings.NewReplacer("rpc Peek (Note)", "rpc Peek (Memo)", "message Note {\n  string by = 1;", "message Memo {\n  int32 by = 1;").Replace(breakBase), Wire, "rpc Links.Peek takes Memo, was Note"},
		"renamed other repeated":     {strings.NewReplacer("rpc Peek (Note)", "rpc Peek (Memo)", "message Note {\n  string by = 1;", "message Memo {\n  repeated string by = 1;").Replace(breakBase), Wire, "rpc Links.Peek takes Memo, was Note"},
		"renamed other number":       {strings.NewReplacer("rpc Peek (Note)", "rpc Peek (Memo)", "message Note {\n  string by = 1;", "message Memo {\n  string by = 2;").Replace(breakBase), Wire, "rpc Links.Peek takes Memo, was Note"},
		"mcp dropped":                {edit(t, "  // @mcp\n", ""), Contract, "is no longer an MCP tool"},
		"acr added":                  {edit(t, "permission: \"links.write\"", "permission: \"links.write\" acr: \"mfa\""), Contract, "rpc Links.SaveLink needs a sign-in of mfa now"},
		"max_age added":              {edit(t, "permission: \"links.write\"", "permission: \"links.write\" max_age: \"15m\""), Contract, "rpc Links.SaveLink needs a sign-in within the last 15m0s now"},
		"agent narrowed":             {edit(t, "effect: IDEMPOTENT ", "effect: IDEMPOTENT agent: AGENT_CONFIRM "), Contract, "lets an agent do less now: calls it once a person confirms, was calls it freely"},
		"effect riskier for agents":  {edit(t, "effect: IDEMPOTENT ", "effect: MUTATING "), Contract, "lets an agent do less now"},
	} {
		got := breaks(t, c.after)
		found := false
		for _, ch := range got {
			if ch.Level == c.level && strings.Contains(ch.String(), c.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: want %s %q in %v", name, c.level, c.want, got)
		}
	}
}

func TestDroppingOptionalTurnsANullBackIntoAZeroValue(t *testing.T) {
	before := strings.Replace(breakBase, "  int32 count = 2;", "  optional int32 count = 2;", 1)
	changes, err := Breaking("app.proto", before, breakBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Level != JSON || !strings.Contains(changes[0].String(), "field 2 (count) is no longer optional, so unset it is a zero value") {
		t.Fatalf("changes = %v", changes)
	}
}

func TestARenamedPackageIsOneChangeNotOneForEveryTypeInIt(t *testing.T) {
	if c := breaks(t, strings.Replace(breakBase, "package acme.v1;", "package acme.v2;", 1)); len(c) != 1 {
		t.Fatalf("a renamed package = %v", c)
	}
}

func TestAProtoThatDoesNotCompileIsAnErrorNamingWhichSide(t *testing.T) {
	if _, err := Breaking("app.proto", "syntax = \"proto3\"; message {", breakBase); err == nil || !strings.HasPrefix(err.Error(), "before: ") {
		t.Errorf("a broken old proto = %v", err)
	}
	if _, err := Breaking("app.proto", breakBase, "nope"); err == nil || !strings.HasPrefix(err.Error(), "after: ") {
		t.Errorf("a broken new proto = %v", err)
	}
}

const enumMapBase = breakHead + `enum Priority {
  PRIORITY_UNSPECIFIED = 0;
  HIGH = 1;
  LOW = 2;
}
enum Channel {
  CHANNEL_UNSPECIFIED = 0;
}
message Ev {
  Priority priority = 1;
  map<string, string> data = 2;
  map<string, Ev> children = 3;
}
service S { rpc Send (Ev) returns (Empty); }
`

func TestAnEnumOrAMapChangeIsReportedAtItsLevel(t *testing.T) {
	if c, err := Breaking("app.proto", enumMapBase, enumMapBase); err != nil || len(c) != 0 {
		t.Fatalf("an unchanged proto with an enum and maps broke %v, %v", c, err)
	}
	for name, c := range map[string]struct {
		after string
		level Level
		want  string
	}{
		"value removed":     {strings.Replace(enumMapBase, "  LOW = 2;\n", "", 1), Wire, "enum Priority value 2 (LOW) was removed"},
		"value renamed":     {strings.Replace(enumMapBase, "LOW = 2;", "MINOR = 2;", 1), JSON, "enum Priority value 2 is MINOR in JSON, was LOW"},
		"value reserved":    {strings.Replace(enumMapBase, "  LOW = 2;\n", "  reserved 2;\n", 1), JSON, "enum Priority value 2 (LOW) was removed"},
		"map value type":    {strings.Replace(enumMapBase, "map<string, string> data", "map<string, int64> data", 1), Wire, "field 2 (data) is map<string, int64>, was map<string, string>"},
		"map key type":      {strings.Replace(enumMapBase, "map<string, string> data", "map<int32, string> data", 1), Wire, "field 2 (data) is map<int32, string>, was map<string, string>"},
		"enum of a field":   {strings.Replace(enumMapBase, "Priority priority = 1;", "Channel priority = 1;", 1), JSON, "field 1 (priority) is Channel, was Priority"},
		"enum to int":       {strings.Replace(enumMapBase, "Priority priority = 1;", "int32 priority = 1;", 1), JSON, "field 1 (priority) is int32, was Priority"},
		"enum type rename":  {strings.NewReplacer("enum Priority {", "enum Level {", "Priority priority = 1;", "Level priority = 1;").Replace(enumMapBase), Contract, "field 1 (priority) is Level, was Priority"},
		"map value widened": {strings.Replace(enumMapBase, "map<string, string> data", "map<string, bytes> data", 1), JSON, "field 2 (data) is map<string, bytes>, was map<string, string>"},
		"map becomes list":  {strings.Replace(enumMapBase, "map<string, string> data = 2;", "repeated string data = 2;", 1), Wire, "field 2 (data)"},
	} {
		got, err := Breaking("app.proto", enumMapBase, c.after)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		found := false
		for _, ch := range got {
			if ch.Level == c.level && strings.Contains(ch.String(), c.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: want %s %q in %v", name, c.level, c.want, got)
		}
		if c.level != Wire {
			for _, ch := range got {
				if ch.Level == Wire && strings.Contains(ch.String(), "field ") {
					t.Errorf("%s: the wire is unchanged but %v was reported", name, ch)
				}
			}
		}
	}
}

func TestOnlyATighterRateBreaksACaller(t *testing.T) {
	at := func(rate string) string {
		return edit(t, "permission: \"links.write\"", "permission: \"links.write\" "+rate)
	}
	minute := at(`rate: { calls: 60 window: "1m" per: CALLER }`)
	for name, c := range map[string]struct {
		before, after string
		breaks        bool
	}{
		"added":         {breakBase, minute, true},
		"dropped":       {minute, breakBase, false},
		"the same":      {minute, minute, false},
		"fewer":         {minute, at(`rate: { calls: 30 window: "1m" per: CALLER }`), true},
		"more":          {minute, at(`rate: { calls: 90 window: "1m" per: CALLER }`), false},
		"a longer wait": {minute, at(`rate: { calls: 60 window: "1h" per: CALLER }`), true},
		"a new cap":     {minute, at(`rate: { calls: 60 window: "1m" per: CALLER } in_flight: { calls: 2 per: CALLER }`), true},
		"a wider cap":   {at(`in_flight: { calls: 2 per: CALLER }`), at(`in_flight: { calls: 3 per: CALLER }`), false},
		"a tighter cap": {at(`in_flight: { calls: 2 per: CALLER }`), at(`in_flight: { calls: 1 per: CALLER }`), true},
		"background":    {breakBase, at(`background: true`), false},
		"per everyone":  {minute, at(`rate: { calls: 60 window: "1m" per: ALL }`), true},
	} {
		found, err := Breaking("app.proto", c.before, c.after)
		if err != nil {
			t.Fatal(err)
		}
		if (len(found) > 0) != c.breaks {
			t.Errorf("%s = %v, want a break %v", name, found, c.breaks)
		}
	}
}

func TestOnlyAShorterMaxAgeBreaksACaller(t *testing.T) {
	at := func(age string) string {
		return edit(t, "permission: \"links.write\"", "permission: \"links.write\" max_age: \""+age+"\"")
	}
	for _, c := range []struct {
		before, after string
		want          int
	}{{"15m", "5m", 1}, {"5m", "15m", 0}, {"5m", "5m", 0}} {
		got, err := Breaking("app.proto", at(c.before), at(c.after))
		if err != nil || len(got) != c.want {
			t.Errorf("%s to %s = %v %v, want %d changes", c.before, c.after, got, err, c.want)
		}
	}
}
