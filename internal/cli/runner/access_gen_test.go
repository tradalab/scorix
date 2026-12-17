package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const accessProto = `syntax = "proto3";
package acme.docs;
import "scorix/v1/annotations.proto";
option (scorix.v1.roles) = {
  role: { name: "viewer" permissions: ["docs.read"] description: "Reads docs" }
  role: { name: "editor" permissions: ["docs.read", "docs.write"] }
  role: { name: "root" }
  superuser: "root"
};
message Doc { string id = 1; string title = 2; }
message Docs { repeated Doc docs = 1; }
service Library {
  rpc GetDoc (Doc) returns (Doc) { option (scorix.v1.rpc) = { permission: "docs.read" resource: "doc:{id}" hide_denied: true max_age: "15m" }; }
  rpc ListDocs (Doc) returns (Docs) { option (scorix.v1.rpc) = { permission: "docs.read" resource_list: "doc" }; }
  rpc Purge (Doc) returns (Doc) { option (scorix.v1.rpc) = { permission: "docs.purge" }; }
}
`

const (
	getDocRule   = `kernel.Rule{Permission: "docs.read", Effect: kernel.EffectReadonly, MaxAge: 900000000000, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}, HideDenied: true}`
	listDocsRule = `kernel.Rule{Permission: "docs.read", Effect: kernel.EffectReadonly, ResourceList: "doc"}`
	rolesVar     = "var Roles = []authz.Role{\n" +
		"\t{Name: \"viewer\", Permissions: []string{\"docs.read\"}, Description: \"Reads docs\"},\n" +
		"\t{Name: \"editor\", Permissions: []string{\"docs.read\", \"docs.write\"}},\n" +
		"\t{Name: \"root\", Permissions: []string{}},\n" +
		"}\n\nconst Superuser = \"root\"\n"
)

func generateAccess(t *testing.T) string {
	t.Helper()
	return generateApp(t, accessProto)
}

func generateApp(t *testing.T, proto string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "idl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "idl", "app.proto"), []byte(proto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GenerateProto(context.Background(), GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatalf("GenerateProto: %v", err)
	}
	return dir
}

func TestTheGeneratedRuleCarriesMaxAgeResourceListAndHideDenied(t *testing.T) {
	src, err := genServer(t, accessProto)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`connect.Unary(m, LibraryPath+"GetDoc", ` + getDocRule + `, h.GetDoc)`,
		`connect.Unary(m, LibraryPath+"ListDocs", ` + listDocsRule + `, h.ListDocs)`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("generated server lacks %q:\n%s", want, src)
		}
	}
	b, err := os.ReadFile(filepath.Join(generateAccess(t), "internal", "handler", "handler.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `a.Rule("library:get-doc", `+getDocRule+`)`) {
		t.Errorf("handler.go lacks the GetDoc rule:\n%s", b)
	}
}

func TestTheDeclaredRolesAndSuperuserAreGeneratedForTheAppToRegister(t *testing.T) {
	src, err := genServer(t, accessProto)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(src, rolesVar) || !strings.Contains(src, `"github.com/tradalab/scorix/authz"`) {
		t.Errorf("generated server lacks the roles:\n%s", src)
	}
	b, err := os.ReadFile(filepath.Join(generateAccess(t), "internal", "handler", "handler.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), rolesVar) {
		t.Errorf("handler.go lacks the roles:\n%s", b)
	}
}

func TestAFileWithoutRolesImportsNoAuthz(t *testing.T) {
	src, err := genServer(t, serverProto)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(src, "authz") || strings.Contains(src, "Superuser") {
		t.Errorf("a file with no roles generated them:\n%s", src)
	}
}

func TestTheShellNamesEveryRoleAndPermissionAsConstants(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(generateAccess(t), "shell", "types", "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	ts := string(b)
	for _, want := range []string{
		"export const permissions = [\n  \"docs.purge\",\n  \"docs.read\",\n  \"docs.write\",\n] as const;\nexport type ScorixPermission = (typeof permissions)[number];\n",
		"export const roles = [\n  \"viewer\",\n  \"editor\",\n  \"root\",\n] as const;\nexport type ScorixRole = (typeof roles)[number];\n",
		"export const rolePermissions: Record<ScorixRole, readonly ScorixPermission[]> = {\n  \"viewer\": [\"docs.read\"],\n  \"editor\": [\"docs.read\", \"docs.write\"],\n  \"root\": [],\n};\n",
		"export const superuser = \"root\";\n",
	} {
		if !strings.Contains(ts, want) {
			t.Errorf("shell/types/index.ts lacks %q:\n%s", want, ts)
		}
	}
}

const eventAccessProto = `syntax = "proto3";
package acme.conns;
import "scorix/v1/annotations.proto";
message Conn { string connection_id = 1; string password = 2 [(scorix.v1.field) = { class: SECRET }]; string owner = 3 [(scorix.v1.field) = { class: PII write_only: true }]; }
message Conns { repeated Conn items = 1; }
service Pool {
  rpc ListConns (Conn) returns (Conns) { option (scorix.v1.rpc) = { permission: "conn.read" resource_list: "connection:{connection_id}" }; }
  rpc ListGroups (Conn) returns (Conns) { option (scorix.v1.rpc) = { permission: "conn.read" resource_list: "connection" filter_in_handler: true }; }
  rpc Changed (Conn) returns (Conn) { option (scorix.v1.event) = { permission: "conn.read" resource: "connection:{connection_id}" }; }
  rpc Pinged (Conn) returns (Conn) { option (scorix.v1.event) = {}; }
}
`

func TestAGeneratedAppNamesItsListKeysRequestTypesAndEventReaders(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "idl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "idl", "app.proto"), []byte(eventAccessProto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GenerateProto(context.Background(), GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatalf("GenerateProto: %v", err)
	}
	handler, err := os.ReadFile(filepath.Join(dir, "internal", "handler", "handler.go"))
	if err != nil {
		t.Fatal(err)
	}
	types, err := os.ReadFile(filepath.Join(dir, "internal", "types", "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ResourceList: "connection", ListKey: "connection_id"}`,
		`ResourceList: "connection", FilterInHandler: true}`,
		`a.RequestType(name, (*Req)(nil))`,
		`a.EventRule("pool:changed", kernel.Rule{Permission: "conn.read", Resource: kernel.ResourceRef{Type: "connection", Field: "connection_id"}})`,
	} {
		if !strings.Contains(string(handler), want) {
			t.Errorf("handler.go lacks %q:\n%s", want, handler)
		}
	}
	if strings.Contains(string(handler), `"pool:pinged", kernel.Rule`) {
		t.Errorf("an event with no permission got a rule:\n%s", handler)
	}
	for _, want := range []string{"`json:\"password\" scorix:\"secret\"`", "`json:\"owner\" scorix:\"pii,write_only\"`", "`json:\"connection_id\"`"} {
		if !strings.Contains(string(types), want) {
			t.Errorf("types.go lacks %s:\n%s", want, types)
		}
	}
}

func TestAnInEventIsGeneratedItsRuleAndRequestTypeLikeACommand(t *testing.T) {
	dir := generateApp(t, `syntax = "proto3";
package acme.conns;
import "scorix/v1/annotations.proto";
message Conn { string id = 1; }
message Empty {}
service Pool {
  rpc Touch (Conn) returns (Empty) { option (scorix.v1.rpc) = { permission: "conn.write" resource: "connection:{id}" }; option (scorix.v1.event) = { direction: IN }; }
  rpc Seen (Conn) returns (Empty) { option (scorix.v1.event) = { direction: IN }; }
  rpc Plain (Conn) returns (Empty);
}
`)
	read := func(parts ...string) string {
		b, err := os.ReadFile(filepath.Join(append([]string{dir}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	handler := read("internal", "handler", "handler.go")
	for _, want := range []string{
		`a.Rule("pool:touch", kernel.Rule{Permission: "conn.write", Audit: true, Resource: kernel.ResourceRef{Type: "connection", Field: "id"}})`,
		`a.RequestType("pool:touch", (*types.Conn)(nil))`,
		`a.Rule("pool:seen", kernel.Rule{Audit: true})`,
		`a.Rule("pool:plain", kernel.Rule{Audit: true})`,
	} {
		if !strings.Contains(handler, want) {
			t.Errorf("handler.go lacks %q:\n%s", want, handler)
		}
	}
	if ts := read("shell", "types", "index.ts"); !strings.Contains(ts, `"conn.write"`) {
		t.Errorf("the shell does not name the event's permission:\n%s", ts)
	}
}

func TestACamelCaseFieldIsCheckedUnderTheKeyTheHandlerReads(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(generateApp(t, `syntax = "proto3";
package acme.conns;
import "scorix/v1/annotations.proto";
message Conn { string connectionId = 1; }
message Conns { repeated Conn conns = 1; }
message Changed { string connectionId = 1; }
service Conn2 {
  rpc Drop (Conn) returns (Conn) { option (scorix.v1.rpc) = { permission: "conn.write" resource: "connection:{connectionId}" }; }
  rpc All (Conn) returns (Conns) { option (scorix.v1.rpc) = { permission: "conn.read" resource_list: "connection:{connectionId}" }; }
  rpc OnChanged (Changed) returns (Conn) { option (scorix.v1.event) = { direction: OUT permission: "conn.read" resource: "connection:{connectionId}" }; }
}
`), "internal", "handler", "handler.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"connectionId"`) || strings.Count(string(b), `Field: "connection_id"`) != 2 || !strings.Contains(string(b), `ListKey: "connection_id"`) {
		t.Fatalf("a rule names a key the payload does not have:\n%s", b)
	}
}

func TestAServiceNamedLikeAScorixPackageStillCompiles(t *testing.T) {
	proto := strings.NewReplacer("service Library", "service Kernel").Replace(accessProto) + "service Authz { rpc Ping (Doc) returns (Doc); }\n"
	b, err := os.ReadFile(filepath.Join(generateApp(t, proto), "internal", "handler", "handler.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`scorixkernel "github.com/tradalab/scorix/kernel"`, `scorixauthz "github.com/tradalab/scorix/authz"`,
		"scorixkernel.Rule{", "var Roles = []scorixauthz.Role{", "var _ = scorixkernel.Rule{}", "Effect: scorixkernel.EffectReadonly",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("handler.go lacks %q:\n%s", want, b)
		}
	}
}
