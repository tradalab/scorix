package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type AndroidShortcut struct {
	ID    string `yaml:"id"`
	Label string `yaml:"label"`
	// Labels are the label per language, set by writing label as a map such as {default: Scan, vi: Quét};
	// its default key, else its first, is also Label.
	Labels []WidgetLabel `yaml:"-"`
	// Icon names a drawable in the app's res/drawable; empty leaves the launcher's default.
	Icon string `yaml:"icon"`
	// Route is what the page receives through mod:shortcut:opened when the shortcut is tapped.
	Route string `yaml:"route"`
}

func (s *AndroidShortcut) UnmarshalYAML(n *yaml.Node) error {
	type plain AndroidShortcut
	rest, label := *n, &yaml.Node{}
	rest.Content = nil
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "label" {
			label = n.Content[i+1]
			continue
		}
		rest.Content = append(rest.Content, n.Content[i], n.Content[i+1])
	}
	if err := rest.Decode((*plain)(s)); err != nil {
		return err
	}
	var err error
	s.Label, s.Labels, err = decodeLabel(label, "android.shortcuts")
	return err
}

type AndroidDeepLink struct {
	// Scheme is https unless set to http.
	Scheme string `yaml:"scheme"`
	// Host may start with *. for every subdomain.
	Host string `yaml:"host"`
	// Paths are path prefixes such as /share; none takes every path of the host.
	Paths []string `yaml:"paths"`
	// AutoVerify is true unless set false for https, and must stay unset for http.
	AutoVerify *bool `yaml:"auto_verify"`
}

type androidDeepLink struct {
	Scheme, Host string
	Paths        []string
	AutoVerify   bool
}

var (
	linkHostRe   = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	linkPathRe   = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/-]*$`)
	drawableRe   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	shortcutIDRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

func androidDeepLinks(cfg *ProjectConfig) ([]androidDeepLink, error) {
	if cfg == nil || cfg.Android == nil {
		return nil, nil
	}
	var out []androidDeepLink
	for _, d := range cfg.Android.DeepLinks {
		l := androidDeepLink{Scheme: d.Scheme, Host: d.Host, Paths: d.Paths}
		if l.Scheme == "" {
			l.Scheme = "https"
		}
		if l.Scheme != "https" && l.Scheme != "http" {
			return nil, UsageError(fmt.Errorf("android.deep_links scheme %q must be https or http; an app's own scheme goes in app.protocols", d.Scheme))
		}
		if !linkHostRe.MatchString(l.Host) {
			return nil, UsageError(fmt.Errorf("android.deep_links host %q must be a lowercase domain such as example.com or *.example.com", d.Host))
		}
		for _, p := range l.Paths {
			if !linkPathRe.MatchString(p) {
				return nil, UsageError(fmt.Errorf("android.deep_links %s path %q must start with / and hold only URL path characters", l.Host, p))
			}
		}
		l.AutoVerify = l.Scheme == "https"
		if d.AutoVerify != nil {
			if *d.AutoVerify && l.Scheme == "http" {
				return nil, UsageError(fmt.Errorf("android.deep_links %s: auto_verify needs https", l.Host))
			}
			l.AutoVerify = *d.AutoVerify
		}
		out = append(out, l)
	}
	return out, nil
}

func androidShortcuts(cfg *ProjectConfig) ([]AndroidShortcut, error) {
	if cfg == nil || cfg.Android == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, s := range cfg.Android.Shortcuts {
		if !shortcutIDRe.MatchString(s.ID) || seen[s.ID] {
			return nil, UsageError(fmt.Errorf("android.shortcuts id %q must be unique and letters, digits, _ . or -", s.ID))
		}
		seen[s.ID] = true
		if s.Label == "" {
			return nil, UsageError(fmt.Errorf("android.shortcuts %s needs a label", s.ID))
		}
		if strings.HasPrefix(s.Route, "@") || strings.HasPrefix(s.Route, "?") {
			return nil, UsageError(fmt.Errorf("android.shortcuts %s route %q must not start with @ or ?, which Android reads as a resource reference", s.ID, s.Route))
		}
		if _, err := qualifyLabels("android.shortcuts", s.ID, s.Labels); err != nil {
			return nil, err
		}
		if s.Icon != "" && !drawableRe.MatchString(s.Icon) {
			return nil, UsageError(fmt.Errorf("android.shortcuts %s icon %q must name a drawable such as ic_draw, without its extension", s.ID, s.Icon))
		}
	}
	return cfg.Android.Shortcuts, nil
}

func writeAndroidShortcuts(dir, identifier, debugSuffix, launcher string, shortcuts []AndroidShortcut) error {
	out := filepath.Join(dir, ".scorix", "shortcuts")
	if err := os.RemoveAll(out); err != nil || len(shortcuts) == 0 {
		return err
	}
	appID, err := androidAppID(identifier)
	if err != nil {
		return err
	}
	if strings.HasPrefix(launcher, ".") {
		launcher = appID + launcher
	} else if !strings.Contains(launcher, ".") {
		launcher = appID + "." + launcher
	}
	labels := map[string][]string{}
	for _, s := range shortcuts {
		name := shortcutLabel(s.ID)
		labels["values"] = append(labels["values"], fmt.Sprintf("    <string name=%q>%s</string>", name, androidString(s.Label)))
		qualified, err := qualifyLabels("android.shortcuts", s.ID, s.Labels)
		if err != nil {
			return err
		}
		for _, l := range qualified {
			labels["values-"+l.Lang] = append(labels["values-"+l.Lang], fmt.Sprintf("    <string name=%q>%s</string>", name, l.Text))
		}
	}
	files := map[string]string{
		filepath.Join("main", "res", "xml", "scorix_shortcuts.xml"): shortcutsXML(appID, launcher, shortcuts),
	}
	for dir, lines := range labels {
		files[filepath.Join("main", "res", dir, "scorix_shortcuts.xml")] = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<!-- Code generated by scorix mobile sync from android.shortcuts in scorix.yaml. DO NOT EDIT. -->\n<resources>\n" +
			strings.Join(lines, "\n") + "\n</resources>\n"
	}
	if debugSuffix != "" {
		files[filepath.Join("debug", "res", "xml", "scorix_shortcuts.xml")] = shortcutsXML(appID+debugSuffix, launcher, shortcuts)
	}
	for rel, body := range files {
		path := filepath.Join(out, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func shortcutLabel(id string) string {
	return "scorix_shortcut_" + strings.NewReplacer(".", "_", "-", "_").Replace(id)
}

func shortcutsXML(appID, launcher string, shortcuts []AndroidShortcut) string {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<!-- Code generated by scorix mobile sync from android.shortcuts in scorix.yaml. DO NOT EDIT. -->\n")
	b.WriteString("<shortcuts xmlns:android=\"http://schemas.android.com/apk/res/android\">\n")
	for _, s := range shortcuts {
		fmt.Fprintf(&b, "    <shortcut android:shortcutId=%q android:enabled=\"true\" android:shortcutShortLabel=\"@string/%s\"", s.ID, shortcutLabel(s.ID))
		if s.Icon != "" {
			fmt.Fprintf(&b, " android:icon=\"@drawable/%s\"", s.Icon)
		}
		b.WriteString(">\n")
		fmt.Fprintf(&b, "        <intent android:action=\"dev.scorix.SHORTCUT\" android:targetPackage=%q android:targetClass=%q>\n", appID, launcher)
		fmt.Fprintf(&b, "            <extra android:name=\"dev.scorix.shortcut.id\" android:value=\"%s\" />\n", xmlAttr(s.ID))
		fmt.Fprintf(&b, "            <extra android:name=\"dev.scorix.shortcut.route\" android:value=\"%s\" />\n", xmlAttr(s.Route))
		b.WriteString("        </intent>\n    </shortcut>\n")
	}
	b.WriteString("</shortcuts>\n")
	return b.String()
}

func xmlAttr(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

func printAssetLinksHint(identifier string, links []androidDeepLink) {
	var hosts []string
	for _, l := range links {
		if l.AutoVerify {
			hosts = append(hosts, strings.TrimPrefix(l.Host, "*."))
		}
	}
	if len(hosts) == 0 {
		return
	}
	appID, _ := androidAppID(identifier)
	fmt.Printf("==> App Links: serve https://%s/.well-known/assetlinks.json naming package %s and the SHA-256 of the key Play signs with (Play Console > Test and release > App integrity)\n", strings.Join(hosts, ", https://"), appID)
}
