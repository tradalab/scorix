package runner

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	texttemplate "text/template"

	"github.com/tradalab/scorix/internal/cli/template"
)

const androidSettingsLine = `apply(from = ".scorix/settings.gradle")`

type androidModuleUse struct {
	Mods    map[string]bool
	Android *AndroidConfig
}

var androidModules = map[string]func(androidModuleUse) bool{
	"scorix-biometric":    func(u androidModuleUse) bool { return u.Mods["biometric"] },
	"scorix-googlesignin": func(u androidModuleUse) bool { return u.Mods["googlesignin"] },
	"scorix-bluetooth":    func(u androidModuleUse) bool { return u.Mods["bluetooth"] },
	"scorix-foreground":   func(u androidModuleUse) bool { return u.Mods["foreground"] },
	"scorix-location":     func(u androidModuleUse) bool { return u.Mods["geolocation"] },
	"scorix-notification": func(u androidModuleUse) bool { return u.Mods["notification"] },
	"scorix-recorder":     func(u androidModuleUse) bool { return u.Mods["recorder"] },
	"scorix-scanner":      func(u androidModuleUse) bool { return u.Mods["scanner"] },
	"scorix-widget": func(u androidModuleUse) bool {
		return u.Mods["widget"] && u.Android != nil && len(u.Android.Widgets) > 0
	},
	"scorix-work": func(u androidModuleUse) bool { return u.Android != nil && u.Android.BackgroundRefresh },
	"scorix-play": func(u androidModuleUse) bool { return u.Mods["review"] || u.Mods["appupdate"] },
}

type androidProject struct {
	Name string
	Dir  string
}

func androidModulesFor(mods map[string]bool, cfg *ProjectConfig) []string {
	u := androidModuleUse{Mods: mods}
	if cfg != nil {
		u.Android = cfg.Android
	}
	var names []string
	for name, on := range androidModules {
		if on(u) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func androidWidgetWarning(mods map[string]bool, cfg *ProjectConfig) string {
	if !mods["widget"] || (cfg != nil && cfg.Android != nil && len(cfg.Android.Widgets) > 0) {
		return ""
	}
	return "warning: the widget module is on but android.widgets is empty, so the Android app gets no :scorix-widget and every widget call returns no_plugin; add a widget to android.widgets or turn the module off"
}

var androidModulesByImport = []string{"bluetooth"}

func androidAppModules(root string, cfg *ProjectConfig) (map[string]bool, error) {
	mods, err := appModules(root, cfg)
	if err != nil {
		return nil, err
	}
	imported, err := importedModulePackages(root, androidModulesByImport)
	if err != nil {
		return nil, err
	}
	for _, p := range imported {
		mods[p] = true
	}
	return mods, nil
}

func importedModulePackages(root string, wanted []string) ([]string, error) {
	seen := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly|parser.ParseComments)
		if err != nil || ast.IsGenerated(f) {
			return nil
		}
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			if rest, ok := strings.CutPrefix(ip, modulePrefix); ok && slices.Contains(wanted, rest) {
				seen[rest] = true
			}
		}
		return nil
	})
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, err
}

func enabledAndroidModules(root string, cfg *ProjectConfig) ([]string, error) {
	mods, err := androidAppModules(root, cfg)
	if err != nil {
		return nil, err
	}
	return androidModulesFor(mods, cfg), nil
}

func copyAndroidModules(lib, dir string, names []string) error {
	dst := filepath.Join(dir, ".scorix", "modules")
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	for _, name := range names {
		src := filepath.Join(lib, name)
		if _, err := os.Stat(filepath.Join(src, "build.gradle.kts")); err != nil {
			return fmt.Errorf("scorix.yaml turns on the Android module %s, but the scorix in go.mod has no %s", name, src)
		}
		fmt.Printf("==> Copying Android module %s -> %s\n", name, filepath.Join(dst, name))
		if err := copySourceTree(src, filepath.Join(dst, name)); err != nil {
			return err
		}
	}
	return nil
}

func copyInventory(lib, dir string) error {
	dst := filepath.Join(dir, ".scorix", "manifest-inventory.json")
	src := filepath.Join(lib, "manifest-inventory.json")
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return os.RemoveAll(dst)
	}
	return copyFile(src, dst)
}

func writeAndroidSettings(dir string, names []string) error {
	projects := []androidProject{{"scorix", ".scorix/host"}}
	for _, n := range names {
		projects = append(projects, androidProject{n, ".scorix/modules/" + n})
	}
	src, err := template.ReadFile(template.MobileSettings)
	if err != nil {
		return err
	}
	tpl, err := texttemplate.New("settings.gradle").Parse(src)
	if err != nil {
		return err
	}
	var out strings.Builder
	if err := tpl.Execute(&out, projects); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, ".scorix"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, ".scorix", "settings.gradle"), []byte(out.String()+"\n"), 0o644)
}

func androidSettingsWarning(dir string, names []string) string {
	b, err := os.ReadFile(filepath.Join(dir, "settings.gradle.kts"))
	if err != nil || strings.Contains(string(b), ".scorix/settings.gradle") {
		return ""
	}
	need := "none yet, but the next one scorix.yaml turns on will fail the build"
	if len(names) > 0 {
		need = strings.Join(names, ", ") + " - the build fails without them"
	}
	return fmt.Sprintf("warning: android/settings.gradle.kts does not apply .scorix/settings.gradle, so Gradle does not see the Android modules scorix.yaml turns on (%s); add this line after include(\":app\"):\n    %s", need, androidSettingsLine)
}
