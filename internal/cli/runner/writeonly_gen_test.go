package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const writeOnlyProto = `syntax = "proto3";
package acme.keys;
import "scorix/v1/annotations.proto";
message Key {
  string id = 1;
  string api_key = 2 [(scorix.v1.field) = { write_only: true }];
}
service Keys {
  rpc Put (Key) returns (Key) { option (scorix.v1.http) = { put: "/v1/keys/{id}" body: "*" }; }
}
`

func generateWriteOnly(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "idl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "idl", "app.proto"), []byte(writeOnlyProto), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GenerateProto(context.Background(), GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatalf("GenerateProto: %v", err)
	}
	return dir
}

func TestTheShellTypeOfAWriteOnlyFieldSaysWhetherItIsSet(t *testing.T) {
	dir := generateWriteOnly(t)
	b, err := os.ReadFile(filepath.Join(dir, "shell", "types", "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	ts := string(b)
	if !strings.Contains(ts, "  api_key: string;\n  readonly api_keySet?: boolean;\n") || strings.Contains(ts, "idSet") {
		t.Fatalf("shell/types/index.ts:\n%s", ts)
	}
}

func TestADesktopTypeListsItsWriteOnlyFieldsForTheIPCWriter(t *testing.T) {
	dir := generateWriteOnly(t)
	b, err := os.ReadFile(filepath.Join(dir, "internal", "types", "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	want := "type Key struct {\n\tId     string `json:\"id\"`\n\tApiKey string `json:\"api_key\" scorix:\"write_only\"`\n}\n\nfunc (Key) WriteOnlyFields() []string {\n\treturn []string{\"api_key\"}\n}\n"
	if got := string(b); !strings.Contains(got, want) || strings.Count(got, "WriteOnlyFields") != 1 {
		t.Fatalf("internal/types/types.go:\n%s", got)
	}
}

func TestTheOpenAPIMarksAWriteOnlyFieldWriteOnly(t *testing.T) {
	key := string(mustJSON(t, genOpenAPI(t, writeOnlyProto, "1")["components"].(map[string]any)["schemas"].(map[string]any)["Key"]))
	if !strings.Contains(key, `"apiKey":{"type":"string","writeOnly":true}`) || !strings.Contains(key, `"id":{"type":"string"}`) {
		t.Fatalf("Key schema = %s", key)
	}
}
