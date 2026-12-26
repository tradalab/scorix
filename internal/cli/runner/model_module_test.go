package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAModelImportsByTheModulePathNotTheAppName(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"scorix.yaml":    "name: studio\nproto: idl/app.proto\nmodel:\n  schema: idl/schema.sql\n",
		"go.mod":         "module example.com/live/studio\n\ngo 1.27.0\n",
		"idl/app.proto":  "syntax = \"proto3\";\npackage app;\nmessage E {}\nservice Healthz { rpc Ping (E) returns (E); }\n",
		"idl/schema.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL);\n",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := GenerateProto(t.Context(), GenerateProtoOptions{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if err := GenerateModel(t.Context(), GenerateModelOptions{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	named := 0
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, ".go") {
			return err
		}
		b, err := os.ReadFile(path)
		if strings.Contains(string(b), `"studio/`) {
			t.Errorf("%s imports by the app's name", path)
		}
		named += strings.Count(string(b), `"example.com/live/studio/idl"`)
		return err
	})
	if err != nil || named == 0 {
		t.Errorf("no file imports the schema package by the module path (%v)", err)
	}
}
