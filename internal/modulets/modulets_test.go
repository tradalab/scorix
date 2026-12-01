package modulets

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// CI's drift guard: a module's exposed methods and its TS fragment change together.
func TestFragmentsAreCurrent(t *testing.T) {
	if err := Generate("../..", true); err != nil {
		t.Fatal(err)
	}
}

func TestExposedCountsAMethodOnceAcrossPlatformFiles(t *testing.T) {
	dir := t.TempDir()
	for name, tag := range map[string]string{"open_android.go": "android", "open_other.go": "!android"} {
		src := "//go:build " + tag + "\n\npackage demo\n\nfunc register(m any) { module.Expose(m, \"Open\", nil) }\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := exposed(dir)
	if err != nil || len(got) != 1 || got[0].name != "Open" {
		t.Fatalf("err %v, methods %+v", err, got)
	}
}

func TestAHandlerReturningOnlyAnErrorIsVoidInTypeScript(t *testing.T) {
	raw, err := os.ReadFile("../cli/template/static/codegen/shell/modules/browser.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `scorix.invoke<void>("mod:browser:OpenUrl"`) {
		t.Fatalf("browser.ts types OpenUrl as something other than void:\n%s", raw)
	}
}

func TestAnEmittedEventBecomesATypedSubscriber(t *testing.T) {
	raw, err := os.ReadFile("../cli/template/static/codegen/shell/modules/updater.ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`onProgress: (cb: (e: UpdaterProgress) => void) => scorix.on("mod:updater:progress", cb)`,
		`onDownloaded: (cb: (e: UpdaterResult) => void) => scorix.on("mod:updater:downloaded", cb)`,
		"export interface UpdaterProgress {",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("updater.ts lacks %q", want)
		}
	}
}

func TestEveryEmittedEventIsDeclared(t *testing.T) {
	for _, m := range Modules {
		declared := map[string]bool{}
		for _, e := range m.Events {
			declared[e.Name] = true
		}
		paths, _ := filepath.Glob(filepath.Join("../../module", m.Dir, "*.go"))
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				i := map[string]int{"emit": 0, "EmitEvent": 1}[sel.Sel.Name]
				if (sel.Sel.Name != "emit" && sel.Sel.Name != "EmitEvent") || len(call.Args) <= i {
					return true
				}
				lit, ok := call.Args[i].(*ast.BasicLit)
				if !ok {
					return true
				}
				if name, err := strconv.Unquote(lit.Value); err == nil && !declared[name] {
					t.Errorf("module/%s emits %q, which modulets.Modules does not declare as an Event", m.Dir, name)
				}
				return true
			})
		}
	}
}
