package app

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/webreq"
)

// WebOrigins is an Auth that knows the public origins web mode is reached at, such as
// https://app.example.com; their host names join the Host values web mode answers.
type WebOrigins interface {
	WebOrigins() []string
}

const defaultHSTS = "max-age=31536000"

type hostGate struct {
	port  string
	names []hostName
	any   bool
	trust webreq.Trust
}

type hostName struct {
	name, port string
	suffix     bool
}

func (a *App) webGuard(port string) (hostGate, string, error) {
	g := hostGate{port: port}
	var errs []error
	for _, h := range a.webHostList() {
		if h == "*" {
			g.any = true
			continue
		}
		n, err := parseHostName(h)
		if err != nil {
			errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_HOSTS (or Options.WebHosts) %w", err))
			continue
		}
		g.names = append(g.names, n)
	}
	for _, o := range a.webOriginList() {
		u, err := url.Parse(strings.TrimSpace(o))
		if err != nil || u.Hostname() == "" {
			errs = append(errs, fmt.Errorf("scorix web: the public origin %q is not scheme://host[:port]", o))
			continue
		}
		n := hostName{name: strings.ToLower(u.Hostname())}
		if isLoopbackName(n.name) {
			n.port = u.Port()
		}
		g.names = append(g.names, n)
	}
	hsts, err := a.hstsValue()
	if err != nil {
		errs = append(errs, err)
	}
	trust, old, err := webreq.TrustFromEnv(os.Getenv)
	if err != nil {
		errs = append(errs, fmt.Errorf("scorix web: %w", err))
	}
	g.trust = trust
	for _, name := range old {
		logger.Warn("scorix web: "+name+" is deprecated; set "+webreq.EnvTrustedProxies+", one list of proxies for the scheme, host and client address", "env", name)
	}
	a.mu.Lock()
	guarded := a.guarded
	a.mu.Unlock()
	if g.any && !guarded {
		errs = append(errs, errors.New("scorix web: SCORIX_WEB_HOSTS=* answers any host name, which lets a rebinding name reach a web mode that signs no one in; list the names instead"))
	}
	return g, hsts, errors.Join(errs...)
}

func (a *App) webHostList() []string {
	out := append([]string(nil), a.opts.WebHosts...)
	for _, h := range strings.Split(os.Getenv("SCORIX_WEB_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

func (a *App) webOriginList() []string {
	var out []string
	if o := strings.TrimSpace(os.Getenv("SCORIX_WEB_ORIGIN")); o != "" {
		out = append(out, o)
	}
	if wo, ok := a.auth.(WebOrigins); ok && a.authFailure() == nil {
		out = append(out, wo.WebOrigins()...)
	}
	return out
}

func parseHostName(h string) (hostName, error) {
	h = strings.ToLower(strings.TrimSpace(h))
	n := hostName{name: h}
	if name, port, err := net.SplitHostPort(h); err == nil {
		n.name, n.port = name, port
	}
	if rest, ok := strings.CutPrefix(n.name, "*."); ok {
		n.name, n.suffix = "."+rest, true
	}
	if n.name == "" || strings.ContainsAny(n.name, "/@?#* ") {
		return n, fmt.Errorf("names %q, which is not a host name, host:port, *.domain or *", h)
	}
	return n, nil
}

func splitHost(host string) (name, port string) {
	if n, p, err := net.SplitHostPort(host); err == nil {
		return strings.ToLower(n), p
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")), ""
}

func (g hostGate) allows(host string) bool {
	name, port := splitHost(host)
	if name == "" {
		return false
	}
	loopback := isLoopbackName(name)
	if loopback && (g.port == "" || port == g.port || (port == "" && g.port == "80")) {
		return true
	}
	if !loopback && (net.ParseIP(name) != nil || g.any) {
		return true
	}
	for _, n := range g.names {
		matched := name == n.name || (n.suffix && strings.HasSuffix(name, n.name))
		if matched && (n.port == port || (n.port == "" && !loopback)) {
			return true
		}
	}
	return false
}

func (g hostGate) refuses(r *http.Request, view webreq.View) (host string, refused bool) {
	if !g.allows(view.Host) {
		return view.Host, true
	}
	if fromLoopback(r) && !g.allows(r.Host) {
		return r.Host, true
	}
	return "", false
}

func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && isLoopbackIP(host)
}

func (g hostGate) namesSome() bool { return g.any || len(g.names) > 0 }

func isLoopbackName(name string) bool { return name == "localhost" || isLoopbackIP(name) }

func isLoopbackIP(name string) bool {
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

func (a *App) hstsValue() (string, error) {
	v := strings.TrimSpace(a.opts.HSTS)
	from := "Options.HSTS"
	if v == "" {
		v, from = strings.TrimSpace(os.Getenv("SCORIX_WEB_HSTS")), "SCORIX_WEB_HSTS"
	}
	switch {
	case v == "":
		return defaultHSTS, nil
	case v == "off":
		return "", nil
	case strings.HasPrefix(strings.ToLower(v), "max-age="):
		return v, nil
	}
	return "", fmt.Errorf("scorix web: %s is %q; set off or a Strict-Transport-Security value starting with max-age=", from, v)
}

func guardHosts(g hostGate, hsts string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		view := g.trust.View(r)
		if host, refused := g.refuses(r, view); refused {
			http.Error(w, fmt.Sprintf("misdirected request: this server does not answer to host %q; add it to SCORIX_WEB_HOSTS or SCORIX_WEB_ORIGIN", host), http.StatusMisdirectedRequest)
			return
		}
		if hsts != "" && view.Secure() {
			w.Header().Set("Strict-Transport-Security", hsts)
		}
		next.ServeHTTP(w, webreq.With(r.WithContext(kernel.WithAddress(r.Context(), view.ClientIP)), view))
	})
}

func (a *App) refuseUnnamedHosts(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	g, _, err := a.webGuard(port)
	if err != nil {
		return err
	}
	if isLoopbackHost(host) || g.namesSome() {
		return nil
	}
	return fmt.Errorf("scorix web: %s is reachable from the network but no host name is configured, so every name but an IP address would get 421; set SCORIX_WEB_ORIGIN (the public origin) or SCORIX_WEB_HOSTS (names, *.domain, or * to accept any name behind a sign-in)", addr)
}
