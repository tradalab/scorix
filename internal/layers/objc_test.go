package layers

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The raw purego calls behind the macOS 14 launch crash, and their cousins.
// objc.RegisterClass takes NULL protocols without complaint, objc.GetProtocol
// answers NULL for a protocol the runtime has not loaded, and objc.SendSuper
// recurses forever on a KVO-swizzled object. internal/mac wraps each of them
// (DefineClass, Protocols, SendSuper); nothing else may call them directly.
// objc.Send[T] is here for cost, not safety: it builds a trampoline per call,
// and mac.Send caches one per result type.
var rawObjC = regexp.MustCompile(`\bobjc\.(?:RegisterClass\b|GetProtocol\b|SendSuper\b|Send\[)`)

// The method form, objc.ID.SendSuper, has the same KVO recursion and is written
// on any value (self.SendSuper(cmd)); only mac.SendSuper is allowed.
var methodSendSuper = regexp.MustCompile(`(\w*)\.SendSuper\b`)

func rawCall(line string) bool {
	if rawObjC.MatchString(line) {
		return true
	}
	for _, m := range methodSendSuper.FindAllStringSubmatch(line, -1) {
		if m[1] != "mac" {
			return true
		}
	}
	return false
}

func TestRawCallPatterns(t *testing.T) {
	for line, want := range map[string]bool{
		`objc.RegisterClass("X", sup, nil, nil, nil)`:   true,
		`p := objc.GetProtocol("NSWindowDelegate")`:     true,
		`objc.Send[uint64](obj, sel)`:                   true,
		`self.SendSuper(cmd, arg)`:                      true,
		`objc.ID(x).SendSuper(cmd)`:                     true,
		`mac.SendSuper(self, cls("WKWebView"), cmd, a)`: false,
		`mac.Send[uint64](obj, sel)`:                    false,
		`obj.Send(sel("count"))`:                        false,
	} {
		if got := rawCall(line); got != want {
			t.Errorf("rawCall(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestRawObjectiveCRuntimeCallsStayInInternalMac(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(repo, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch {
			case strings.HasPrefix(d.Name(), ".") && rel != ".",
				d.Name() == "testdata", d.Name() == "node_modules", d.Name() == "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(rel, "internal/mac/") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if rawCall(line) && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				t.Errorf("%s:%d: %s - use internal/mac (DefineClass, Protocols, SendSuper, Send)", rel, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
