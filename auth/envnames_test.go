package auth

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestEveryWebVariableTheModuleReadsIsInEnvNames(t *testing.T) {
	declared := New(Options{}).EnvNames()
	covered := func(name string) bool {
		return slices.ContainsFunc(declared, func(p string) bool {
			if prefix, ok := strings.CutSuffix(p, "*"); ok {
				return strings.HasPrefix(name, prefix)
			}
			return p == name
		})
	}
	core := []string{"SCORIX_WEB_TRUSTED_PROXIES"}
	literal := regexp.MustCompile(`"(SCORIX_WEB_[A-Z0-9_]+)"`)
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range literal.FindAllStringSubmatch(string(src), -1) {
			name := m[1]
			if strings.HasSuffix(name, "_") {
				name += "X"
			}
			if !covered(name) && !slices.Contains(core, name) {
				t.Errorf("%s reads %s, which EnvNames leaves out, so web mode would refuse to start with it set", path, m[1])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
