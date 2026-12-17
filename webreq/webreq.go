// Package webreq is web mode's one view of where a request came from: its scheme, host and
// client address, believing X-Forwarded-* only from a trusted proxy.
package webreq

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// EnvTrustedProxies names the proxies whose forwarding headers count: a comma-separated list
// of CIDRs such as 10.0.0.0/8.
const EnvTrustedProxies = "SCORIX_TRUSTED_PROXIES"

// DeprecatedEnv are the earlier names of EnvTrustedProxies; each still adds to the list.
var DeprecatedEnv = []string{"SCORIX_CLIENT_IP_PROXIES", "SCORIX_WEB_TRUSTED_PROXIES"}

// Trust is the proxies whose X-Forwarded-For, -Proto and -Host count. With none configured a
// loopback peer counts, so a proxy on the same machine works with no setting.
type Trust struct {
	proxies []netip.Prefix
}

// ParseTrust reads a comma-separated list of CIDRs; from names the setting in the error.
func ParseTrust(from, spec string) (Trust, error) {
	var t Trust
	for _, s := range strings.Split(spec, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return Trust{}, fmt.Errorf("%s holds %q, not a CIDR such as 10.0.0.0/8", from, s)
		}
		if p.Addr().Is4In6() && p.Bits() < mappedBits {
			return Trust{}, fmt.Errorf("%s holds %q, an IPv4-mapped range that matches no IPv4 peer; write it as IPv4, such as 10.0.0.0/8", from, s)
		}
		t.proxies = append(t.proxies, unmapped(p))
	}
	return t, nil
}

// TrustFromEnv reads EnvTrustedProxies and every DeprecatedEnv name into one list; used
// names the deprecated ones that were set.
func TrustFromEnv(getenv func(string) string) (t Trust, used []string, err error) {
	for _, name := range append([]string{EnvTrustedProxies}, DeprecatedEnv...) {
		v := getenv(name)
		if strings.TrimSpace(v) == "" {
			continue
		}
		one, err := ParseTrust(name, v)
		if err != nil {
			return Trust{}, nil, err
		}
		t.proxies = append(t.proxies, one.proxies...)
		if name != EnvTrustedProxies {
			used = append(used, name)
		}
	}
	return t, used, nil
}

// TrustOf trusts exactly proxies; none trusts a loopback peer only.
func TrustOf(proxies []netip.Prefix) Trust {
	var t Trust
	for _, p := range proxies {
		t.proxies = append(t.proxies, unmapped(p))
	}
	return t
}

const mappedBits = 96

func unmapped(p netip.Prefix) netip.Prefix {
	if p.Addr().Is4In6() && p.Bits() >= mappedBits {
		p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-mappedBits)
	}
	return p.Masked()
}

// Proxies is the configured list, nil when none is: a caller that must not fall back to
// loopback, such as one trusting an identity header, reads this.
func (t Trust) Proxies() []netip.Prefix { return slices.Clone(t.proxies) }

func (t Trust) trusts(peer netip.Addr) bool {
	if len(t.proxies) == 0 {
		return peer.IsLoopback()
	}
	return slices.ContainsFunc(t.proxies, func(p netip.Prefix) bool { return p.Contains(peer) })
}

// View is where a request came from, as web mode believes it.
type View struct {
	// Scheme is "https" or "http".
	Scheme string
	// Host is the host the client asked for, with any port.
	Host string
	// ClientIP is the client's address without a port, for throttling and audit; it never
	// authenticates.
	ClientIP string
}

// Secure reports whether the client reached web mode over HTTPS.
func (v View) Secure() bool { return v.Scheme == "https" }

// Origin is scheme://host.
func (v View) Origin() string { return v.Scheme + "://" + v.Host }

// View is r as t believes it: behind a trusted proxy the last value of each X-Forwarded-*
// header, the one that proxy wrote; from any other peer the connection alone.
func (t Trust) View(r *http.Request) View {
	v := View{Scheme: "http", Host: r.Host, ClientIP: peerHost(r.RemoteAddr)}
	if r.TLS != nil {
		v.Scheme = "https"
	}
	peer, err := netip.ParseAddr(v.ClientIP)
	if err != nil {
		return v
	}
	peer = peer.Unmap()
	v.ClientIP = peer.String()
	if !t.trusts(peer) {
		return v
	}
	if ip, ok := hopAddr(lastHop(r.Header, "X-Forwarded-For")); ok {
		v.ClientIP = ip.Unmap().String()
	}
	switch strings.ToLower(lastHop(r.Header, "X-Forwarded-Proto")) {
	case "https":
		v.Scheme = "https"
	case "http":
		v.Scheme = "http"
	}
	if h := lastHop(r.Header, "X-Forwarded-Host"); h != "" {
		v.Host = h
	}
	return v
}

func hopAddr(hop string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(hop); err == nil {
		return ap.Addr(), true
	}
	ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(hop, "["), "]"))
	return ip, err == nil
}

func peerHost(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func lastHop(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) == 0 {
		return ""
	}
	parts := strings.Split(values[len(values)-1], ",")
	return strings.TrimSpace(parts[len(parts)-1])
}

type viewKey struct{}

// With returns r carrying v, as web mode does before any handler runs.
func With(r *http.Request, v View) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), viewKey{}, v))
}

// Of is the View web mode computed for r; a request that did not come through web mode, such
// as one a test builds, gets the view of a configuration with no proxy.
func Of(r *http.Request) View { return Trust{}.Of(r) }

// Of is the View web mode computed for r, else t.View(r).
func (t Trust) Of(r *http.Request) View {
	if v, ok := r.Context().Value(viewKey{}).(View); ok {
		return v
	}
	return t.View(r)
}
