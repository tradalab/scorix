package runner

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const androidPermissionPrefix = "android.permission."

var permissionRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)

// ManifestReport is what a build's merged Android manifest asks for, and where each request comes from.
type ManifestReport struct {
	Variant     string               `json:"variant"`
	Permissions []ManifestPermission `json:"permissions"`
	Components  []ManifestComponent  `json:"components,omitempty"`
	Unknown     []string             `json:"unknown,omitempty"`
}

// ManifestPermission names a uses-permission and its sources; none means no module, yaml or app manifest asked for it.
type ManifestPermission struct {
	Name    string   `json:"name"`
	Sources []string `json:"sources"`
}

// ManifestComponent is an activity, provider, receiver or service a library put in the app.
type ManifestComponent struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Module string `json:"module"`
}

type androidInventory struct {
	Modules map[string]inventoryModule `json:"modules"`
}

type inventoryModule struct {
	Dependencies []string         `json:"dependencies"`
	Permissions  []string         `json:"permissions"`
	Components   []string         `json:"components"`
	Removed      []inventoryEntry `json:"removed,omitempty"`
}

type inventoryEntry struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type manifestXML struct {
	Package     string        `xml:"package,attr"`
	Permissions []androidName `xml:"uses-permission"`
	Sdk23       []androidName `xml:"uses-permission-sdk-23"`
	App         struct {
		Activities []androidName `xml:"activity"`
		Aliases    []androidName `xml:"activity-alias"`
		Providers  []androidName `xml:"provider"`
		Receivers  []androidName `xml:"receiver"`
		Services   []androidName `xml:"service"`
	} `xml:"application"`
}

type parsedManifest struct {
	Package     string
	Permissions []string
	Components  []string
}

func parseManifest(path string) (parsedManifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return parsedManifest{}, err
	}
	var m manifestXML
	if err := xml.Unmarshal(b, &m); err != nil {
		return parsedManifest{}, fmt.Errorf("%s: %w", path, err)
	}
	out := parsedManifest{Package: m.Package}
	for _, p := range append(m.Permissions, m.Sdk23...) {
		if !slices.Contains(out.Permissions, p.Name) {
			out.Permissions = append(out.Permissions, p.Name)
		}
	}
	for _, g := range []struct {
		kind string
		list []androidName
	}{{"activity", m.App.Activities}, {"activity", m.App.Aliases}, {"provider", m.App.Providers}, {"receiver", m.App.Receivers}, {"service", m.App.Services}} {
		for _, c := range g.list {
			name := c.Name
			if strings.HasPrefix(name, ".") && m.Package != "" {
				name = m.Package + name
			}
			out.Components = append(out.Components, g.kind+" "+name)
		}
	}
	sort.Strings(out.Permissions)
	sort.Strings(out.Components)
	return out, nil
}

func androidPermissions(cfg *ProjectConfig) ([]string, error) {
	if cfg == nil || cfg.Android == nil {
		return nil, nil
	}
	var out []string
	for _, p := range cfg.Android.Permissions {
		if !permissionRe.MatchString(p) {
			return nil, UsageError(fmt.Errorf("android.permissions %q: not a permission name", p))
		}
		if !strings.Contains(p, ".") {
			p = androidPermissionPrefix + p
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

func androidManifestCheck(cfg *ProjectConfig) (string, error) {
	mode := ""
	if cfg != nil && cfg.Android != nil {
		mode = cfg.Android.ManifestCheck
	}
	switch mode {
	case "":
		return "warn", nil
	case "warn", "error", "off":
		return mode, nil
	}
	return "", UsageError(fmt.Errorf("android.manifest_check %q: want warn, error or off", mode))
}

func readInventory(path string) (androidInventory, error) {
	var inv androidInventory
	b, err := os.ReadFile(path)
	if err != nil {
		return inv, err
	}
	if err := json.Unmarshal(b, &inv); err != nil {
		return inv, fmt.Errorf("%s: %w", path, err)
	}
	return inv, nil
}

func shortModule(name string) string {
	if s := strings.TrimPrefix(name, "scorix-"); s != name {
		return s
	}
	return "core"
}

func buildManifestReport(variant string, merged, app parsedManifest, inv androidInventory, modules, yamlPerms []string) ManifestReport {
	r := ManifestReport{Variant: variant}
	on := append([]string{"scorix"}, modules...)
	declares := func(list []string, name string) bool {
		return slices.ContainsFunc(list, func(e string) bool {
			return strings.ReplaceAll(e, "${applicationId}", merged.Package) == name
		})
	}
	for _, perm := range merged.Permissions {
		var src []string
		for _, m := range on {
			if declares(inv.Modules[m].Permissions, perm) {
				src = append(src, shortModule(m))
			}
		}
		if slices.Contains(yamlPerms, perm) {
			src = append(src, "app (android.permissions)")
		}
		if slices.Contains(app.Permissions, perm) {
			src = append(src, "app (manifest)")
		}
		if len(src) == 0 {
			r.Unknown = append(r.Unknown, perm)
		}
		r.Permissions = append(r.Permissions, ManifestPermission{Name: perm, Sources: src})
	}
	for _, c := range merged.Components {
		if slices.Contains(app.Components, c) || strings.Contains(c, " dev.scorix.app.") {
			continue
		}
		owner := "?"
		for _, m := range on {
			if declares(inv.Modules[m].Components, c) {
				owner = shortModule(m)
				break
			}
		}
		kind, name, _ := strings.Cut(c, " ")
		r.Components = append(r.Components, ManifestComponent{Kind: kind, Name: name, Module: owner})
	}
	return r
}

func printManifestReport(w io.Writer, r ManifestReport) {
	width := 0
	for _, p := range r.Permissions {
		width = max(width, len(strings.TrimPrefix(p.Name, androidPermissionPrefix)))
	}
	fmt.Fprintf(w, "permissions (%s):\n", r.Variant)
	if len(r.Permissions) == 0 {
		fmt.Fprintln(w, "  none")
	}
	for _, p := range r.Permissions {
		src := strings.Join(p.Sources, ", ")
		if src == "" {
			src = "UNKNOWN - no module, android.permissions or app manifest asks for it"
		}
		fmt.Fprintf(w, "  %-*s  %s\n", width, strings.TrimPrefix(p.Name, androidPermissionPrefix), src)
	}
	if len(r.Components) > 0 {
		fmt.Fprintln(w, "components from libraries:")
		for _, c := range r.Components {
			fmt.Fprintf(w, "  %s %s   %s\n", c.Kind, c.Name, c.Module)
		}
	}
}

func checkManifestReport(r ManifestReport, mode string) error {
	if mode == "off" || len(r.Unknown) == 0 {
		return nil
	}
	msg := fmt.Sprintf("the %s manifest asks for %s, which no scorix module, android.permissions or app manifest declares; add it to android.permissions in scorix.yaml if the app needs it, or find the dependency that adds it", r.Variant, strings.Join(r.Unknown, ", "))
	if mode == "error" {
		return exitErrorf(ExitFailed, "unknown_permission", "%s", msg)
	}
	fmt.Println("warning: " + msg)
	return nil
}

func mergedManifestPath(dir, variant string) (string, error) {
	for _, base := range []string{"merged_manifest", "merged_manifests"} {
		root := filepath.Join(dir, "app", "build", "intermediates", base, variant)
		var found string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && found == "" && !d.IsDir() && d.Name() == "AndroidManifest.xml" {
				found = p
			}
			return nil
		})
		if found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("no merged %s manifest under %s", variant, filepath.Join(dir, "app", "build", "intermediates"))
}

func appManifests(dir, variant string) (parsedManifest, error) {
	var out parsedManifest
	for i, set := range []string{"main", variant} {
		m, err := parseManifest(filepath.Join(dir, "app", "src", set, "AndroidManifest.xml"))
		if i > 0 && os.IsNotExist(err) {
			break
		}
		if err != nil {
			return out, err
		}
		out.Permissions = append(out.Permissions, m.Permissions...)
		out.Components = append(out.Components, m.Components...)
	}
	return out, nil
}

func androidManifestReport(dir string, bc *BuildContext, release bool) (*ManifestReport, error) {
	mode, err := androidManifestCheck(bc.cfg)
	if err != nil || mode == "off" {
		return nil, err
	}
	variant := "debug"
	if release {
		variant = "release"
	}
	path, err := mergedManifestPath(dir, variant)
	if err != nil {
		if mode == "error" {
			return nil, err
		}
		fmt.Printf("warning: no permission report: %v\n", err)
		return nil, nil
	}
	merged, err := parseManifest(path)
	if err != nil {
		return nil, err
	}
	app, err := appManifests(dir, variant)
	if err != nil {
		return nil, err
	}
	inv, err := readInventory(filepath.Join(dir, ".scorix", "manifest-inventory.json"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	modules, err := enabledAndroidModules(bc.Root, bc.cfg)
	if err != nil {
		return nil, err
	}
	perms, err := androidPermissions(bc.cfg)
	if err != nil {
		return nil, err
	}
	r := buildManifestReport(variant, merged, app, inv, modules, perms)
	printManifestReport(os.Stdout, r)
	return &r, checkManifestReport(r, mode)
}

func writeManifestReport(path string, r *ManifestReport) error {
	if path == "" || r == nil {
		return nil
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
