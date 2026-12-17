package web

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed locales/*.json
var localeFiles embed.FS

const defaultLang = "en"

var builtin = sync.OnceValues(func() (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	entries, err := localeFiles.ReadDir("locales")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		raw, err := localeFiles.ReadFile("locales/" + e.Name())
		if err != nil {
			return nil, err
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("web: locales/%s: %w", e.Name(), err)
		}
		out[strings.TrimSuffix(e.Name(), ".json")] = m
	}
	return out, nil
})

type catalog map[string]map[string]string

func newCatalog(locales fs.FS, overrides map[string]map[string]string) (catalog, error) {
	base, err := builtin()
	if err != nil {
		return nil, err
	}
	c := catalog{}
	for lang, m := range base {
		c[lang] = maps.Clone(m)
	}
	if locales != nil {
		added, err := readLocales(locales)
		if err != nil {
			return nil, err
		}
		c.merge(added)
	}
	c.merge(overrides)
	return c, nil
}

func readLocales(fsys fs.FS) (map[string]map[string]string, error) {
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("web: the app's locales hold no <lang>.json file")
	}
	out := map[string]map[string]string{}
	for _, name := range names {
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("web: the app's locale %s: %w", name, err)
		}
		out[strings.TrimSuffix(name, ".json")] = m
	}
	return out, nil
}

func (c catalog) merge(overrides map[string]map[string]string) {
	for lang, m := range overrides {
		lang = strings.ToLower(lang)
		if c[lang] == nil {
			c[lang] = maps.Clone(c[defaultLang])
		}
		maps.Copy(c[lang], m)
	}
}

func (c catalog) pick(acceptLanguage string) string {
	if lang, ok := c.best(acceptLanguage); ok {
		return lang
	}
	return defaultLang
}

func (c catalog) best(acceptLanguage string) (string, bool) {
	type choice struct {
		lang string
		q    float64
	}
	var choices []choice
	for _, part := range strings.Split(acceptLanguage, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		q := 1.0
		if v, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				q = f
			}
		}
		tag = strings.ToLower(tag)
		if tag == "" || q <= 0 {
			continue
		}
		if _, ok := c[tag]; !ok {
			tag, _, _ = strings.Cut(tag, "-")
		}
		if _, ok := c[tag]; ok {
			choices = append(choices, choice{tag, q})
		}
	}
	if len(choices) == 0 {
		return "", false
	}
	sort.SliceStable(choices, func(i, j int) bool { return choices[i].q > choices[j].q })
	return choices[0].lang, true
}

type texts struct {
	lang string
	m    map[string]string
	base map[string]string
}

func (c catalog) texts(lang string) texts {
	return texts{lang: lang, m: c[lang], base: c[defaultLang]}
}

func (t texts) Lang() string { return t.lang }

func (t texts) Get(key string, args ...string) string {
	s, ok := t.m[key]
	if !ok {
		s, ok = t.base[key]
	}
	if !ok {
		return key
	}
	for i := 0; i+1 < len(args); i += 2 {
		s = strings.ReplaceAll(s, "{"+args[i]+"}", args[i+1])
	}
	return s
}

func (t texts) wait(d time.Duration) string {
	unit, n := "second", int((d+time.Second-1)/time.Second)
	if d >= 2*time.Minute {
		unit, n = "minute", int((d+time.Minute-1)/time.Minute)
	}
	if n != 1 {
		unit += "s"
	}
	return t.Get(unit, "n", strconv.Itoa(n))
}
