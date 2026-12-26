package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func docsApp(t *testing.T) string {
	t.Helper()
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(repo, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(repo, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	app := strings.Replace(string(mod), "module "+modulePath, "module fixture", 1) + "\nrequire " + modulePath + " v0.0.0\nreplace " + modulePath + " => " + filepath.ToSlash(repo) + "\n"
	for name, body := range map[string]string{"go.mod": app, "go.sum": string(sum)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDocsAnswerFromTheScorixTheAppBuildsWith(t *testing.T) {
	dir := docsApp(t)
	for name, c := range map[string]struct{ topic, symbol, want string }{
		"the list":     {"", "", "transport/connect: "},
		"the contract": {"contract", "", "repeated Cap in_flight"},
		"a package":    {"fault", "", "func New("},
		"a symbol":     {"kernel", "Rule.Hold", "release"},
		"a full path":  {modulePath + "/fault", "CodeOverloaded", "CodeOverloaded"},
	} {
		res := &DocsResult{}
		if err := docs(t.Context(), DocsOptions{Dir: dir, Topic: c.topic, Symbol: c.symbol}, res); err != nil || !strings.Contains(res.Text, c.want) || res.Version != "v0.0.0" {
			t.Errorf("%s: %v, version %q, want %q in\n%.400s", name, err, res.Version, c.want, res.Text)
		}
		if name == "the list" && (strings.Contains(res.Text, "internal/") || strings.Contains(res.Text, "cmd/scorix")) {
			t.Errorf("the list offers packages an app cannot import:\n%s", res.Text)
		}
	}
	for name, opt := range map[string]DocsOptions{
		"an unknown package": {Topic: "nope"}, "an unknown symbol": {Topic: "fault", Symbol: "Nope"},
		"a flag": {Topic: "fault", Symbol: "-src"}, "a symbol alone": {Symbol: "Rule"},
	} {
		opt.Dir = dir
		if err := docs(t.Context(), opt, &DocsResult{}); err == nil {
			t.Errorf("%s was answered", name)
		}
	}
	if err := docs(t.Context(), DocsOptions{Dir: t.TempDir()}, &DocsResult{}); err == nil {
		t.Error("a folder with no app was answered")
	}
}
