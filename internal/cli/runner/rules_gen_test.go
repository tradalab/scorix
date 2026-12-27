package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tradalab/scorix/idl"
	"github.com/tradalab/scorix/idl/scorixpb"
)

const ruledProto = `syntax = "proto3";
package acme;
import "scorix/v1/annotations.proto";
message Link {
  string id = 1 [(scorix.v1.field) = { required: true }];
  string url = 2 [(scorix.v1.field) = { required: true max_len: 40 format: HTTP_URL }];
  string slug = 3 [(scorix.v1.field) = { min_len: 3 pattern: "^[a-z\"]+$" }];
  optional int32 rank = 4 [(scorix.v1.field) = { min: 0 max: 9 }];
  int32 size = 6 [(scorix.v1.field) = { min: 1 }];
  repeated string tags = 5 [(scorix.v1.field) = { min_items: 2 max_items: 4 }];
}
message Reply { string text = 1; }
service Links {
  // Save a link.
  rpc Save (Link) returns (Link) { option (scorix.v1.http) = { put: "/links/{id}" body: "*" }; option (scorix.v1.mcp) = {}; option (scorix.v1.cli) = {}; }
  rpc Drop (Link) returns (Reply) { option (scorix.v1.http) = { delete: "/links/{id}" }; }
}
`

func TestADesktopTypeCarriesItsRulesAndAFlagSchemaDoesNot(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"go.mod": "module example.com/demo\n\ngo 1.26\n", "idl/app.proto": ruledProto} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := GenerateProto(context.Background(), GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	types, err := os.ReadFile(filepath.Join(dir, "internal", "types", "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(types)), " ")
	for _, want := range []string{
		`import "github.com/tradalab/scorix/validate"`,
		`func (Link) FieldRules() map[string]validate.Rules {`,
		`"url": {Required: true, MaxLen: 40, Format: validate.HTTPURL},`,
		`"slug": {MinLen: 3, Pattern: "^[a-z\"]+$"},`,
		`"rank": {Min: validate.Bound(0), Max: validate.Bound(9)},`,
		`"tags": {MinItems: 2, MaxItems: 4},`,
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("types.go lacks %s:\n%s", want, types)
		}
	}
	if strings.Contains(flat, "(Reply) FieldRules") {
		t.Error("a message with no rule got a FieldRules method")
	}
	pf, err := idl.Parse("app.proto", ruledProto)
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[schemaKind]bool{requestSchema: true, flagSchema: false, replySchema: false} {
		s, err := mcpSchema(pf, "Link", kind)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(s, "maxLength") || strings.Contains(s, `"required"`); got != want {
			t.Errorf("schema kind %d carries rules = %v: %s", kind, got, s)
		}
	}
}

func TestEveryFormatHasAConstantAndASchemaName(t *testing.T) {
	for n := range scorixpb.Format_name {
		f := scorixpb.Format(n)
		if f != 0 && (formatConsts[f] == "" || formatNames[f] == "") {
			t.Errorf("%s has no name in the generated code", f)
		}
	}
}

func TestTheOpenAPIDocumentStatesTheRulesOfARequest(t *testing.T) {
	pf, err := idl.Parse("app.proto", ruledProto)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(openAPI(pf, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for name, want := range map[string]string{
		"a field the path fills is not required in the body":     `"required":["url","size"]`,
		"a number whose zero is refused is a required parameter": `{"in":"query","name":"size","required":true,"schema":{"minimum":1,"type":"integer"}}`,
		"an empty slug passes, a short one does not":             `"slug":{"anyOf":[{"maxLength":0},{"minLength":3,"pattern":"^[a-z\"]+$"}],"type":"string"}`,
		"an optional number may be null":                         `"rank":{"anyOf":[{"maximum":9,"minimum":0,"type":"integer"},{"type":"null"}]}`,
		"no tags pass, one does not":                             `"tags":{"anyOf":[{"maxItems":0},{"minItems":2}],"items":{"type":"string"},"maxItems":4,"type":"array"}`,
		"a query parameter is required":                          `{"in":"query","name":"url","required":true,"schema":{"allOf":[{"pattern":"^[hH][tT][tT][pP][sS]?://"}],"format":"uri","maxLength":40,"minLength":1,"type":"string"}}`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("%s: the document lacks %s\n%s", name, want, doc)
		}
	}
}
