package updater

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Auth returns the Authorization value of one request to the update feed, such as
// "Bearer <token>"; empty sends none. An error stops the request.
type Auth func(ctx context.Context) (string, error)

// UseAuth signs requests to the hosts of endpoints, channels and auth_hosts, or to GitHub's API,
// with auth. Call it before the app starts; no other host a manifest or redirect names gets it.
func (m *UpdaterModule) UseAuth(auth Auth) { m.auth = auth }

type authTransport struct {
	base  http.RoundTripper
	auth  Auth
	hosts map[string]bool
}

func (t *authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !t.hosts[strings.ToLower(r.URL.Host)] {
		return t.base.RoundTrip(r)
	}
	if err := checkSecureURL(r.URL.String()); err != nil {
		return nil, err
	}
	value, err := t.auth(r.Context())
	if err != nil {
		return nil, fmt.Errorf("updater: no credential for %s: %w", r.URL.Host, err)
	}
	if value == "" {
		return t.base.RoundTrip(r)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", value)
	return t.base.RoundTrip(r)
}

func (m *UpdaterModule) authorized(c *http.Client) *http.Client {
	if m.auth == nil {
		return c
	}
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c.Transport = &authTransport{base: base, auth: m.auth, hosts: m.authHosts()}
	return c
}

func (m *UpdaterModule) authHosts() map[string]bool {
	hosts := map[string]bool{}
	for _, h := range m.cfg.AuthHosts {
		hosts[strings.ToLower(strings.TrimSpace(h))] = true
	}
	add := func(raw string) {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			hosts[strings.ToLower(u.Host)] = true
		}
	}
	if gh, ok := m.provider.(*GitHubProvider); ok {
		add(gh.apiURL)
	}
	for _, e := range m.allEndpoints() {
		add(strings.TrimSpace(e))
	}
	return hosts
}

func (m *UpdaterModule) allEndpoints() []string {
	if m.cfg.Provider == "github" {
		return nil
	}
	out := append([]string(nil), m.cfg.Endpoints...)
	for _, c := range m.cfg.Channels {
		out = append(out, c...)
	}
	return out
}

var placeholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)

func expandEndpoint(endpoint, currentVersion, platformKey string) (string, error) {
	target, format, _ := strings.Cut(platformKey, ".")
	goos, arch, _ := strings.Cut(target, "-")
	values := map[string]string{"current_version": currentVersion, "target": target, "os": goos, "arch": arch, "format": format}
	var unknown string
	fill := func(part string, escape func(string) string) string {
		return placeholder.ReplaceAllStringFunc(part, func(p string) string {
			v, ok := values[strings.TrimSpace(p[2:len(p)-2])]
			if !ok {
				unknown = p
			}
			return escape(v)
		})
	}
	path, query, hasQuery := strings.Cut(endpoint, "?")
	out := fill(path, url.PathEscape)
	if hasQuery {
		out += "?" + fill(query, url.QueryEscape)
	}
	if unknown != "" {
		return "", fmt.Errorf("updater: endpoint %q has an unknown placeholder %s; use {{current_version}}, {{target}}, {{os}}, {{arch}} or {{format}}", endpoint, unknown)
	}
	return out, nil
}

func (m *UpdaterModule) checkEndpoints() error {
	for _, h := range m.cfg.AuthHosts {
		if h = strings.TrimSpace(h); h == "" || strings.ContainsAny(h, "/?#@ ") {
			return fmt.Errorf("updater: auth_hosts entry %q must be a bare host or host:port, such as cdn.example.com", h)
		}
	}
	for _, e := range m.allEndpoints() {
		out, err := expandEndpoint(e, "1.0.0", "linux-amd64")
		if err != nil {
			return err
		}
		if u, err := url.Parse(strings.TrimSpace(out)); err == nil && strings.Contains(hostPart(e), "{{") {
			return fmt.Errorf("updater: endpoint %q has a placeholder in its host (%s); only the path and query may change", e, u.Host)
		}
	}
	return nil
}

func hostPart(raw string) string {
	_, rest, _ := strings.Cut(raw, "://")
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}
