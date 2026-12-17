package webreq

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func request(peer string, headers ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://app.internal/", nil)
	r.RemoteAddr = peer
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	return r
}

func TestAnUntrustedPeerIsSeenAsItsOwnConnection(t *testing.T) {
	trust, err := ParseTrust("x", "10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	v := trust.View(request("203.0.113.9:4000", "X-Forwarded-Proto", "https", "X-Forwarded-For", "198.51.100.1", "X-Forwarded-Host", "evil.example"))
	if v != (View{Scheme: "http", Host: "app.internal", ClientIP: "203.0.113.9"}) {
		t.Fatalf("view = %+v", v)
	}
}

func TestATrustedProxyNamesTheSchemeHostAndClientItAppendedLast(t *testing.T) {
	trust, _ := ParseTrust("x", "10.0.0.0/8")
	v := trust.View(request("10.1.2.3:4000",
		"X-Forwarded-Proto", "http, https", "X-Forwarded-For", "6.6.6.6, 198.51.100.1",
		"X-Forwarded-For", "198.51.100.7", "X-Forwarded-Host", "app.example.com"))
	if v != (View{Scheme: "https", Host: "app.example.com", ClientIP: "198.51.100.7"}) {
		t.Fatalf("view = %+v", v)
	}
}

func TestWithNoProxyConfiguredOnlyLoopbackForwards(t *testing.T) {
	if v := (Trust{}).View(request("[::1]:4000", "X-Forwarded-Proto", "https")); !v.Secure() {
		t.Error("a loopback proxy's https was ignored with no list configured")
	}
	trust, _ := ParseTrust("x", "10.0.0.0/8")
	if v := trust.View(request("127.0.0.1:4000", "X-Forwarded-Proto", "https")); v.Secure() {
		t.Error("loopback forwarded although the configured list leaves it out")
	}
	r := request("192.0.2.1:4000")
	r.TLS = &tls.ConnectionState{}
	if v := (Trust{}).View(r); !v.Secure() {
		t.Error("a TLS connection is not secure")
	}
}

func TestTheDeprecatedNamesAddToTheOneList(t *testing.T) {
	env := map[string]string{"SCORIX_TRUSTED_PROXIES": "10.0.0.0/8", "SCORIX_CLIENT_IP_PROXIES": "192.168.0.0/16", "SCORIX_WEB_TRUSTED_PROXIES": "172.16.0.0/12"}
	trust, used, err := TrustFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if len(trust.Proxies()) != 3 || strings.Join(used, ",") != "SCORIX_CLIENT_IP_PROXIES,SCORIX_WEB_TRUSTED_PROXIES" {
		t.Fatalf("proxies %v, deprecated %v", trust.Proxies(), used)
	}
	env["SCORIX_WEB_TRUSTED_PROXIES"] = "tailnet"
	if _, _, err := TrustFromEnv(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_TRUSTED_PROXIES") {
		t.Fatalf("a bad CIDR: %v", err)
	}
}

func TestARequestWebModeSawKeepsItsView(t *testing.T) {
	r := With(request("203.0.113.9:4000"), View{Scheme: "https", Host: "a", ClientIP: "1.2.3.4"})
	if Of(r).ClientIP != "1.2.3.4" || !Of(r).Secure() {
		t.Fatalf("Of = %+v", Of(r))
	}
}

func TestAForwardedClientMayCarryAPort(t *testing.T) {
	for hop, want := range map[string]string{
		"198.51.100.1":          "198.51.100.1",
		"198.51.100.1:4711":     "198.51.100.1",
		"2001:db8::1":           "2001:db8::1",
		"[2001:db8::1]":         "2001:db8::1",
		"[2001:db8::1]:4711":    "2001:db8::1",
		"::ffff:198.51.100.1":   "198.51.100.1",
		"unknown":               "127.0.0.1",
		"198.51.100.1:nonsense": "127.0.0.1",
	} {
		if got := (Trust{}).View(request("127.0.0.1:4000", "X-Forwarded-For", hop)).ClientIP; got != want {
			t.Errorf("%q: client %s, want %s", hop, got, want)
		}
	}
}

func TestAnIPv4MappedProxyRangeMatchesItsIPv4PeersOrIsRefused(t *testing.T) {
	trust, err := ParseTrust("x", "::ffff:10.0.0.0/104")
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range []Trust{trust, TrustOf([]netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")})} {
		if !tr.trusts(netip.MustParseAddr("10.1.2.3")) || tr.trusts(netip.MustParseAddr("11.1.2.3")) {
			t.Errorf("proxies %v", tr.Proxies())
		}
	}
	if _, err := ParseTrust("x", "::ffff:10.0.0.0/90"); err == nil || !strings.Contains(err.Error(), "matches no IPv4 peer") {
		t.Errorf("a mapped range wider than IPv4: %v", err)
	}
}
