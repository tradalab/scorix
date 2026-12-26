package idl

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMaxAgeResourceAndHideDeniedAreRead(t *testing.T) {
	r := rpcs(t, `service S {
  rpc GetThing (Req) returns (Empty) { option (scorix.v1.rpc) = { permission: "things.read" resource: "thing:{id}" hide_denied: true max_age: "15m" }; }
  rpc ByPage (Req) returns (Empty) { option (scorix.v1.rpc) = { permission: "things.read" resource: "page:{page}" }; }
  rpc ListThings (Req) returns (Empty) { option (scorix.v1.rpc) = { permission: "things.read" resource_list: "thing" }; }
  rpc ListGroups (Req) returns (Empty) { option (scorix.v1.rpc) = { permission: "things.read" resource_list: "thing" filter_in_handler: true }; }
  rpc Watch (Req) returns (stream Empty) { option (scorix.v1.rpc) = { permission: "things.read" resource: "thing:{id}" }; }
}`)
	got := r["GetThing"]
	if got.MaxAge != 15*time.Minute || !reflect.DeepEqual(got.Resource, &ResourceRef{Type: "thing", Field: "id"}) || !got.HideDenied {
		t.Errorf("GetThing = max_age %v resource %+v hide %v", got.MaxAge, got.Resource, got.HideDenied)
	}
	if !reflect.DeepEqual(r["ByPage"].Resource, &ResourceRef{Type: "page", Field: "page"}) {
		t.Errorf("ByPage resource = %+v", r["ByPage"].Resource)
	}
	if r["ListThings"].ResourceList != "thing" || r["ListThings"].Resource != nil {
		t.Errorf("ListThings = %+v %q", r["ListThings"].Resource, r["ListThings"].ResourceList)
	}
	if r["ListThings"].FilterInHandler || !r["ListGroups"].FilterInHandler || r["ListGroups"].ResourceList != "thing" {
		t.Errorf("filter_in_handler: ListThings %v, ListGroups %+v", r["ListThings"].FilterInHandler, r["ListGroups"])
	}
	if r["Watch"].Resource == nil {
		t.Errorf("a server stream has its request at admit time, so it may name a resource")
	}
}

func TestAResourceOrMaxAgeThatCannotHoldIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ opt, sig, want string }{
		"bad max_age":             {`permission: "p" max_age: "soon"`, "(Req) returns (Empty)", `max_age "soon" is not a positive Go duration`},
		"zero max_age":            {`permission: "p" max_age: "0s"`, "(Req) returns (Empty)", `max_age "0s"`},
		"anonymous max_age":       {`anonymous: true max_age: "5m"`, "(Req) returns (Empty)", "takes anonymous callers"},
		"no braces":               {`permission: "p" resource: "thing:id"`, "(Req) returns (Empty)", `resource "thing:id" is not type:{field}`},
		"no type":                 {`permission: "p" resource: "{id}"`, "(Req) returns (Empty)", "is not type:{field}"},
		"missing field":           {`permission: "p" resource: "thing:{nope}"`, "(Req) returns (Empty)", "reads field nope, which Req does not have"},
		"repeated field":          {`permission: "p" resource: "thing:{tags}"`, "(Req) returns (Empty)", "is not a single string or integer"},
		"client stream":           {`permission: "p" resource: "thing:{id}"`, "(stream Req) returns (Empty)", "streams its request"},
		"bidi stream":             {`permission: "p" resource: "thing:{id}"`, "(stream Req) returns (stream Empty)", "streams its request"},
		"no permission":           {`resource: "thing:{id}"`, "(Req) returns (Empty)", "no permission to check on it"},
		"bad list type":           {`permission: "p" resource_list: "thing:id"`, "(Req) returns (Empty)", `resource_list "thing:id" is not a resource type`},
		"list key missing":        {`permission: "p" resource_list: "thing:{id}"`, "(Req) returns (Empty)", "reads field id of each element, which no repeated message of Empty has"},
		"list no permission":      {`resource_list: "thing"`, "(Req) returns (Empty)", "names no permission to filter it by"},
		"handler filters nothing": {`permission: "p" filter_in_handler: true`, "(Req) returns (Empty)", "names no resource_list to filter by"},
		"handler with list key":   {`permission: "p" resource_list: "thing:{id}" filter_in_handler: true`, "(Req) returns (Empty)", "use the bare type thing"},
		"hide with no target":     {`permission: "p" hide_denied: true`, "(Req) returns (Empty)", "names no resource to hide"},
	} {
		svc := "service S { rpc Do " + c.sig + " { option (scorix.v1.rpc) = { " + c.opt + " }; } }"
		if _, err := Parse("app.proto", httpHead+svc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestARateIsReadAndOneThatCannotHoldIsRefused(t *testing.T) {
	got := parsed(t, `service S { rpc Do (Req) returns (Empty) { option (scorix.v1.rpc) = { rate: { calls: 60 window: "1m" per: CALLER } rate: { calls: 5 window: "1s" per: ADDRESS } }; } }`)["Do"]
	if want := []Rate{{60, time.Minute, "caller"}, {5, time.Second, "address"}}; !reflect.DeepEqual(got.Rates, want) {
		t.Errorf("rates = %+v, want %+v", got.Rates, want)
	}
	for name, c := range map[string]struct{ opt, event, want string }{
		"no calls":       {`rate: { window: "1m" per: ALL }`, "", "calls above 0"},
		"no window":      {`rate: { calls: 1 per: ALL }`, "", `window "" is not a positive Go duration`},
		"no per":         {`rate: { calls: 1 window: "1m" }`, "", "needs per"},
		"anonymous":      {`anonymous: true rate: { calls: 1 window: "1m" per: CALLER }`, "", "use ADDRESS"},
		"the same twice": {`rate: { calls: 1 window: "1m" per: ALL } rate: { calls: 2 window: "60s" per: ALL }`, "", "keep the smaller"},
		"an event":       {`rate: { calls: 1 window: "1m" per: ALL }`, `option (scorix.v1.event) = { direction: IN };`, "no reply to refuse with"},
	} {
		svc := "service S { rpc Do (Req) returns (Empty) { option (scorix.v1.rpc) = { " + c.opt + " }; " + c.event + " } }"
		if _, err := Parse("app.proto", traitHead+svc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestACapAndBackgroundAreReadAndWhatCannotHoldIsRefused(t *testing.T) {
	got := parsed(t, `service S { rpc Do (Req) returns (Empty) { option (scorix.v1.rpc) = { in_flight: { calls: 2 per: CALLER } background: true }; } }`)["Do"]
	if want := []Cap{{2, "caller"}}; !reflect.DeepEqual(got.Caps, want) || !got.Background {
		t.Errorf("caps = %+v, background = %v", got.Caps, got.Background)
	}
	for name, c := range map[string]struct{ opt, event, want string }{
		"no calls":       {`in_flight: { per: ALL }`, "", "calls above 0"},
		"no per":         {`in_flight: { calls: 1 }`, "", "needs per"},
		"anonymous":      {`anonymous: true in_flight: { calls: 1 per: TENANT }`, "", "use ADDRESS"},
		"the same twice": {`in_flight: { calls: 1 per: ALL } in_flight: { calls: 2 per: ALL }`, "", "keep the smaller"},
		"an event":       {`background: true`, `option (scorix.v1.event) = { direction: IN };`, "no reply to refuse with"},
	} {
		svc := "service S { rpc Do (Req) returns (Empty) { option (scorix.v1.rpc) = { " + c.opt + " }; " + c.event + " } }"
		if _, err := Parse("app.proto", traitHead+svc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

const rolesHead = `syntax = "proto3";
package acme;
import "scorix/v1/annotations.proto";
`

const rolesTail = `
message Empty {}
service S { rpc Do (Empty) returns (Empty); }
`

func TestDeclaredRolesAreReadInOrder(t *testing.T) {
	f, err := Parse("app.proto", rolesHead+`option (scorix.v1.roles) = {
  role: { name: "viewer" permissions: ["things.read"] description: "Reads things" }
  role: { name: "editor" permissions: ["things.read", "things.write"] }
  role: { name: "root" }
  superuser: "root"
};`+rolesTail)
	if err != nil {
		t.Fatal(err)
	}
	want := []Role{
		{Name: "viewer", Permissions: []string{"things.read"}, Description: "Reads things"},
		{Name: "editor", Permissions: []string{"things.read", "things.write"}},
		{Name: "root"},
	}
	if !reflect.DeepEqual(f.Roles, want) || f.Superuser != "root" {
		t.Fatalf("roles = %+v superuser %q", f.Roles, f.Superuser)
	}
}

func TestARolePermissionFollowsTheRPCPermissionSyntax(t *testing.T) {
	for name, c := range map[string]struct{ roles, want string }{
		"spaced permission":    {`role: { name: "a" permissions: ["things read"] }`, `role a permission "things read" is empty or holds whitespace`},
		"empty permission":     {`role: { name: "a" permissions: [""] }`, `permission "" is empty`},
		"spaced role":          {`role: { name: "a b" }`, `role "a b" is empty or holds whitespace`},
		"duplicate role":       {`role: { name: "a" } role: { name: "a" }`, "declares role a twice"},
		"duplicate grant":      {`role: { name: "a" permissions: ["p", "p"] }`, "lists permission p twice"},
		"undeclared superuser": {`role: { name: "a" } superuser: "root"`, "superuser root is not a declared role"},
	} {
		src := rolesHead + "option (scorix.v1.roles) = { " + c.roles + " };" + rolesTail
		if _, err := Parse("app.proto", src); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

const rolesBase = rolesHead + `option (scorix.v1.roles) = {
  role: { name: "viewer" permissions: ["things.read"] }
  role: { name: "editor" permissions: ["things.read", "things.write"] }
};
message Empty {}
service S {
  rpc Get (Empty) returns (Empty) { option (scorix.v1.rpc) = { permission: "things.read" }; }
  rpc Put (Empty) returns (Empty) { option (scorix.v1.rpc) = { permission: "things.write" }; }
}
`

func roleBreaks(t *testing.T, before, after string) []string {
	t.Helper()
	changes, err := Breaking("app.proto", before, after)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range changes {
		out = append(out, c.String())
	}
	return out
}

func TestARoleThatLosesAPermissionBreaks(t *testing.T) {
	after := strings.Replace(rolesBase, `["things.read", "things.write"]`, `["things.read"]`, 1)
	got := roleBreaks(t, rolesBase, after)
	want := []string{
		"contract: role editor no longer grants things.write",
		"contract: rpc S.Put needs permission things.write, which no declared role grants",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %q, want %q", got, want)
	}
}

func TestARemovedRoleBreaksForWhatItGranted(t *testing.T) {
	after := strings.Replace(rolesBase, `  role: { name: "viewer" permissions: ["things.read"] }`+"\n", "", 1)
	got := roleBreaks(t, rolesBase, after)
	if want := []string{"contract: role viewer was removed, so whoever holds it loses things.read"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %q, want %q", got, want)
	}
}

func TestAnRPCWhosePermissionNoRoleHoldsBreaksOnlyWhenRolesAreDeclared(t *testing.T) {
	moved := strings.Replace(rolesBase, `permission: "things.write"`, `permission: "things.admin"`, 1)
	if got := roleBreaks(t, rolesBase, moved); !slices.Contains(got, "contract: rpc S.Put needs permission things.admin, which no declared role grants") {
		t.Errorf("changes = %q, want the unheld permission reported", got)
	}
	noRoles := strings.Replace(rolesBase, rolesBase[len(rolesHead):strings.Index(rolesBase, "message Empty")], "", 1)
	noRolesMoved := strings.Replace(noRoles, `permission: "things.write"`, `permission: "things.admin"`, 1)
	for _, c := range roleBreaks(t, noRoles, noRolesMoved) {
		if strings.Contains(c, "no declared role grants") {
			t.Errorf("a file without roles reported %q", c)
		}
	}
	if got := roleBreaks(t, moved, moved); len(got) != 0 {
		t.Errorf("an unchanged file broke %q", got)
	}
}

func TestAddingAGrantOrARoleBreaksNothing(t *testing.T) {
	after := strings.Replace(rolesBase, `["things.read"] }`, `["things.read", "things.list"] }
  role: { name: "owner" permissions: ["things.write"] }`, 1)
	if got := roleBreaks(t, rolesBase, after); len(got) != 0 {
		t.Fatalf("changes = %q, want none", got)
	}
}

const keyedHead = `syntax = "proto3";
package acme;
import "scorix/v1/annotations.proto";
message Req { string id = 1; }
message Conn { string connection_id = 1; repeated string tags = 2; }
message Conns { repeated Conn items = 1; }
`

func TestAListKeyedByAnotherFieldNamesThatFieldOfTheElement(t *testing.T) {
	f, err := Parse("app.proto", keyedHead+`service S {
  rpc ListConns (Req) returns (Conns) { option (scorix.v1.rpc) = { permission: "conn.read" resource_list: "connection:{connection_id}" }; }
  rpc ListPlain (Req) returns (Conns) { option (scorix.v1.rpc) = { permission: "conn.read" resource_list: "connection" }; }
}`)
	if err != nil {
		t.Fatal(err)
	}
	keyed, plain := f.Services[0].RPCs[0], f.Services[0].RPCs[1]
	if keyed.ResourceList != "connection" || keyed.ListKey != "connection_id" {
		t.Errorf("keyed = %q %q", keyed.ResourceList, keyed.ListKey)
	}
	if plain.ResourceList != "connection" || plain.ListKey != "" {
		t.Errorf("bare = %q %q", plain.ResourceList, plain.ListKey)
	}
	for _, key := range []string{"tags", "nope"} {
		_, err := Parse("app.proto", keyedHead+`service S { rpc ListConns (Req) returns (Conns) { option (scorix.v1.rpc) = { permission: "conn.read" resource_list: "connection:{`+key+`}" }; } }`)
		if err == nil || !strings.Contains(err.Error(), "reads field "+key+" of each element") {
			t.Errorf("key %s: err = %v", key, err)
		}
	}
}

func TestAnOutEventNamesWhoMayReceiveIt(t *testing.T) {
	f, err := Parse("app.proto", keyedHead+`service S {
  rpc Changed (Conn) returns (Req) { option (scorix.v1.event) = { permission: "conn.read" resource: "connection:{connection_id}" }; }
  rpc Ping (Req) returns (Req) { option (scorix.v1.event) = { permission: "conn.read" }; }
  rpc Open (Req) returns (Req) { option (scorix.v1.event) = {}; }
}`)
	if err != nil {
		t.Fatal(err)
	}
	r := f.Services[0].RPCs
	if r[0].Permission != "conn.read" || !reflect.DeepEqual(r[0].Resource, &ResourceRef{Type: "connection", Field: "connection_id"}) {
		t.Errorf("Changed = %q %+v", r[0].Permission, r[0].Resource)
	}
	if r[1].Permission != "conn.read" || r[1].Resource != nil || r[2].Permission != "" {
		t.Errorf("Ping = %q %+v, Open = %q", r[1].Permission, r[1].Resource, r[2].Permission)
	}
	for name, c := range map[string]struct{ opt, want string }{
		"in event":        {`direction: IN permission: "conn.read"`, "only an OUT event is delivered"},
		"no permission":   {`resource: "connection:{connection_id}"`, "needs a permission"},
		"bad resource":    {`permission: "conn.read" resource: "connection"`, "is not type:{field}"},
		"missing field":   {`permission: "conn.read" resource: "connection:{id}"`, "reads field id, which Conn does not have"},
		"repeated field":  {`permission: "conn.read" resource: "connection:{tags}"`, "is not a single string or integer"},
		"two permissions": {`permission: "conn.read"`, "say one"},
	} {
		rule := ""
		if name == "two permissions" {
			rule = `option (scorix.v1.rpc) = { permission: "conn.write" }; `
		}
		svc := "service S { rpc Changed (Conn) returns (Req) { " + rule + "option (scorix.v1.event) = { " + c.opt + " }; } }"
		if _, err := Parse("app.proto", keyedHead+svc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestAnInEventTakesTheRuleOfACallButNothingThatActsOnAReply(t *testing.T) {
	parse := func(opt, event string) (RPC, error) {
		f, err := Parse("app.proto", keyedHead+`service S { rpc Touch (Conn) returns (Conns) { option (scorix.v1.rpc) = { `+opt+` }; option (scorix.v1.event) = { `+event+` }; } }`)
		if err != nil {
			return RPC{}, err
		}
		return f.Services[0].RPCs[0], nil
	}
	r, err := parse(`permission: "conn.write" resource: "connection:{connection_id}" max_age: "5m" acr: "mfa" audit: false agent: AGENT_DENY timeout: "3s"`, "direction: IN")
	if err != nil {
		t.Fatal(err)
	}
	if r.Permission != "conn.write" || r.Resource == nil || r.MaxAge != 5*time.Minute || r.Acr != "mfa" || r.Audit || r.Agent != "deny" || r.Timeout != 3*time.Second {
		t.Errorf("Touch = %+v", r)
	}
	for name, c := range map[string]struct{ opt, want string }{
		"replay":        {`replay: true`, "replay on an IN event"},
		"resource_list": {`permission: "p" resource_list: "connection"`, "resource_list on an IN event"},
		"hide_denied":   {`permission: "p" resource: "connection:{connection_id}" hide_denied: true`, "hide_denied on an IN event"},
	} {
		if _, err := parse(c.opt, "direction: IN"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestAnOutEventCannotAskForASignIn(t *testing.T) {
	for _, opt := range []string{`acr: "mfa"`, `max_age: "5m"`} {
		_, err := Parse("app.proto", `syntax = "proto3";
package acme.v1;
import "scorix/v1/annotations.proto";
message A { string id = 1; }
service S { rpc Told (A) returns (A) { option (scorix.v1.event) = { direction: OUT permission: "a.read" }; option (scorix.v1.rpc) = { permission: "a.read" `+opt+` }; } }
`)
		if err == nil || !strings.Contains(err.Error(), "OUT event") {
			t.Errorf("%s: %v", opt, err)
		}
	}
}
