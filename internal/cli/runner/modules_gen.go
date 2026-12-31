package runner

import "sort"

type builtinModule struct {
	Import  string
	Package string
}

// The built-in modules whose New takes no arguments, by the name scorix.yaml keys them on
// (the module's Name, so http and log differ from their packages).
var builtinModules = map[string]builtinModule{
	"account":      {"github.com/tradalab/scorix/module/account", "account"},
	"appupdate":    {"github.com/tradalab/scorix/module/appupdate", "appupdate"},
	"audio":        {"github.com/tradalab/scorix/module/audio", "audio"},
	"biometric":    {"github.com/tradalab/scorix/module/biometric", "biometric"},
	"googlesignin": {"github.com/tradalab/scorix/module/googlesignin", "googlesignin"},
	"browser":      {"github.com/tradalab/scorix/module/browser", "browser"},
	"clipboard":    {"github.com/tradalab/scorix/module/clipboard", "clipboard"},
	"dialog":       {"github.com/tradalab/scorix/module/dialog", "dialog"},
	"env":          {"github.com/tradalab/scorix/module/env", "env"},
	"foreground":   {"github.com/tradalab/scorix/module/foreground", "foreground"},
	"fs":           {"github.com/tradalab/scorix/module/fs", "fs"},
	"haptics":      {"github.com/tradalab/scorix/module/haptics", "haptics"},
	"http":         {"github.com/tradalab/scorix/module/httpfetch", "httpfetch"},
	"geolocation":  {"github.com/tradalab/scorix/module/geolocation", "geolocation"},
	"link":         {"github.com/tradalab/scorix/module/link", "link"},
	"log":          {"github.com/tradalab/scorix/module/logfwd", "logfwd"},
	"notification": {"github.com/tradalab/scorix/module/notification", "notification"},
	"scanner":      {"github.com/tradalab/scorix/module/scanner", "scanner"},
	"recorder":     {"github.com/tradalab/scorix/module/recorder", "recorder"},
	"review":       {"github.com/tradalab/scorix/module/review", "review"},
	"share":        {"github.com/tradalab/scorix/module/share", "share"},
	"shortcut":     {"github.com/tradalab/scorix/module/shortcut", "shortcut"},
	"speech":       {"github.com/tradalab/scorix/module/speech", "speech"},
	"store":        {"github.com/tradalab/scorix/module/store", "store"},
	"template":     {"github.com/tradalab/scorix/module/template", "template"},
	"updater":      {"github.com/tradalab/scorix/module/updater", "updater"},
	"widget":       {"github.com/tradalab/scorix/module/widget", "widget"},
}

// A section enables its module only with `enabled: true`, the same test the runtime makes.
func enabledBuiltins(cfg *ProjectConfig) []builtinModule {
	var names []string
	if cfg != nil {
		for name, section := range cfg.Modules {
			m, _ := section.(map[string]any)
			if on, _ := m["enabled"].(bool); on {
				if _, ok := builtinModules[name]; ok {
					names = append(names, name)
				}
			}
		}
	}
	sort.Strings(names)
	out := make([]builtinModule, 0, len(names))
	for _, n := range names {
		out = append(out, builtinModules[n])
	}
	return out
}
