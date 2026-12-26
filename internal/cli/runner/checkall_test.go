package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const checkAllProto = `syntax = "proto3";
package fixture;
message PingRequest {}
message PingReply { string status = 1; }
service Healthz {
  rpc Ping (PingRequest) returns (PingReply);
}
`

func checkAllFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	all := map[string]string{
		"idl/app.proto": checkAllProto,
		"ok.go":         "package fixture\n\nfunc Add(a, b int) int { return a + b }\n",
	}
	for name, body := range files {
		all[name] = body
	}
	return checkFixture(t, all)
}

func stepNamed(t *testing.T, res *CheckAllResult, name string) CheckStep {
	t.Helper()
	for _, s := range res.Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no step %q in %+v", name, res.Steps)
	return CheckStep{}
}

func TestCheckGoesOnAfterAFailureAndNamesEveryRedGate(t *testing.T) {
	dir := checkAllFixture(t, map[string]string{
		"bad_test.go": "package fixture\n\nimport \"testing\"\n\nfunc TestBad(t *testing.T) { t.Fatal(\"boom\") }\n",
	})
	res := &CheckAllResult{}
	err := checkAll(t.Context(), CheckAllOptions{Dir: dir}, res)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != ExitDrift {
		t.Fatalf("err = %v, want the exit code of the first red gate, drift", err)
	}
	for _, name := range []string{"generate proto --check", "test"} {
		if s := stepNamed(t, res, name); s.OK || len(s.Data) == 0 || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: ok=%v data=%s, error %q", name, s.OK, s.Data, err)
		}
	}
	for _, name := range []string{"validate", "lint"} {
		if s := stepNamed(t, res, name); !s.OK || s.Data != nil {
			t.Errorf("%s: ok=%v data=%s, want green and silent", name, s.OK, s.Data)
		}
	}
	for _, s := range res.Steps {
		if s.Name == "generate model --check" {
			t.Error("an app with no schema was checked for model drift")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "internal")); err == nil {
		t.Error("check wrote generated code into the app")
	}
}

func TestCheckSkipsTheTestsOfAnAppThatDoesNotCompileAndSaysWhereItBreaks(t *testing.T) {
	dir := checkAllFixture(t, map[string]string{
		"internal/logic/notes/add.go": "package notes\n\nfunc Add() int { return \"text\" }\n",
	})
	res := &CheckAllResult{}
	if err := checkAll(t.Context(), CheckAllOptions{Dir: dir}, res); err == nil {
		t.Fatal("an app that does not compile passed")
	}
	if s := stepNamed(t, res, "test"); s.Skipped == "" {
		t.Errorf("test ran on an app that does not compile: %+v", s)
	}
	var lint LintResult
	if err := json.Unmarshal(stepNamed(t, res, "lint").Data, &lint); err != nil {
		t.Fatal(err)
	}
	if len(lint.Findings) != 1 || !strings.HasSuffix(filepath.ToSlash(lint.Findings[0].File), "internal/logic/notes/add.go") || lint.Findings[0].Line != 3 {
		t.Errorf("findings = %+v, want the one broken line", lint.Findings)
	}
}

func TestCheckComparesNoGeneratedCodeWithAContractThatDoesNotParse(t *testing.T) {
	dir := checkAllFixture(t, map[string]string{
		"idl/app.proto": strings.Replace(checkAllProto, "returns (PingReply)", "returns (Ghost)", 1),
	})
	res := &CheckAllResult{}
	if err := checkAll(t.Context(), CheckAllOptions{Dir: dir}, res); err == nil {
		t.Fatal("a broken contract passed")
	}
	if s := stepNamed(t, res, "generate proto --check"); s.Skipped == "" {
		t.Errorf("a parse failure was looked at as drift: %+v", s)
	}
	if s := stepNamed(t, res, "lint"); !s.OK {
		t.Errorf("lint did not run after the failure: %+v", s)
	}
}

func TestCheckAnswersOneDocumentAndRefusesAFolderWithNoApp(t *testing.T) {
	var out bytes.Buffer
	err := CheckAll(context.Background(), CheckAllOptions{Dir: t.TempDir(), JSONOut: &out})
	if err == nil {
		t.Fatal("a folder with no scorix.yaml passed")
	}
	var doc struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
		Exit    int    `json:"exit"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("not one document: %v\n%s", err, out.String())
	}
	if doc.OK || doc.Command != "check" || doc.Exit != ExitUsage {
		t.Errorf("answered %+v, want a usage error", doc)
	}
}

func TestCompileErrorsReadsEveryShapeVetPrintsOnWindowsToo(t *testing.T) {
	got := compileErrors("# fixture/a\nvet: ./a.go:3:9: undefined: x\n# fixture/b\n# [fixture/b]\ninternal/b.go:38:19: unknown field ID\n# fixture/c\nvet.exe: ./c.go:7:2: undefined: y\nexit status 1\n")
	if len(got) != 3 || got[0].Line != 3 || got[1].Package != "fixture/b" || got[1].Line != 38 || got[2].File != "c.go" || got[2].Line != 7 {
		t.Errorf("got %+v", got)
	}
}
