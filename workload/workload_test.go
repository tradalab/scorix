package workload

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

var serial atomic.Int64

func newCA(t *testing.T) *ca {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial.Add(1)), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &ca{cert: c, key: k, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (c *ca) svid(t *testing.T, dir, name, id string, notAfter time.Time) Files {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	u, _ := url.Parse(id)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial.Add(1)), NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, URIs: []*url.URL{u}, DNSNames: []string{"localhost"}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, c.cert, &k.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	f := Files{Cert: filepath.Join(dir, name+".crt"), Key: filepath.Join(dir, name+".key"), CA: filepath.Join(dir, name+"-ca.pem")}
	write := func(p string, b []byte) {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(f.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	write(f.Key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
	write(f.CA, c.pem)
	return f
}

type service struct {
	*httptest.Server
	seen atomic.Value
}

func serve(t *testing.T, f Files, auth Authenticator) *service {
	t.Helper()
	cfg, err := f.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	s := &service{}
	s.Server = httptest.NewUnstartedServer(Capture(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, err := auth.Authenticate(r.Context(), kernel.Call{Procedure: r.URL.Path})
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		p, _ := kernel.PrincipalFrom(ctx)
		s.seen.Store(p)
		_, _ = io.WriteString(w, p.ID)
	})))
	s.Listener = tls.NewListener(s.Listener, cfg)
	s.Start()
	s.URL = strings.Replace(s.URL, "http://", "https://", 1)
	t.Cleanup(s.Close)
	return s
}

func call(t *testing.T, f Files, server, url string) (string, error) {
	t.Helper()
	cfg, err := f.ClientTLS(server)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
	defer c.CloseIdleConnections()
	res, err := c.Get(url)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		return "", &httpError{res.StatusCode, string(b)}
	}
	return string(b), nil
}

type httpError struct {
	code int
	body string
}

func (e *httpError) Error() string { return e.body }

const (
	billing = "spiffe://tradalab.local/ns/prod/sa/billing"
	people  = "spiffe://tradalab.local/ns/prod/sa/people"
)

func TestTwoServicesNameEachOtherBySPIFFEID(t *testing.T) {
	dir, root := t.TempDir(), newCA(t)
	srv := serve(t, root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour)), Authenticator{TrustDomain: "tradalab.local"})
	client := root.svid(t, dir, "people", people, time.Now().Add(time.Hour))
	if got, err := call(t, client, billing, srv.URL+"/x"); err != nil || got != people {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := call(t, client, "spiffe://tradalab.local/ns/prod/sa/other", srv.URL+"/x"); err == nil || !strings.Contains(err.Error(), "not spiffe://tradalab.local/ns/prod/sa/other") {
		t.Fatalf("a server with the wrong ID was trusted: %v", err)
	}
}

func TestACertificateTheBundleDidNotSignOrThatExpiredIsRefused(t *testing.T) {
	dir, root, rogue := t.TempDir(), newCA(t), newCA(t)
	srv := serve(t, root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour)), Authenticator{})
	stranger := rogue.svid(t, dir, "rogue", people, time.Now().Add(time.Hour))
	stranger.CA = root.svid(t, dir, "ca-only", billing, time.Now().Add(time.Hour)).CA
	if _, err := call(t, stranger, "", srv.URL); err == nil {
		t.Error("a certificate from another CA got in")
	}
	old := root.svid(t, dir, "old", people, time.Now().Add(time.Hour))
	clock = func() time.Time { return time.Now().Add(2 * time.Hour) }
	defer func() { clock = time.Now }()
	srv2 := serve(t, root.svid(t, dir, "billing2", billing, time.Now().Add(24*time.Hour)), Authenticator{})
	if _, err := call(t, old, "", srv2.URL); err == nil {
		t.Error("an expired certificate got in")
	}
}

func TestARotatedCertificateIsUsedWithoutARestart(t *testing.T) {
	dir, root := t.TempDir(), newCA(t)
	srv := serve(t, root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour)), Authenticator{})
	client := root.svid(t, dir, "people", people, time.Now().Add(time.Hour))
	cfg, _ := client.ClientTLS("")
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
	get := func() *x509.Certificate {
		t.Helper()
		res, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		c.CloseIdleConnections()
		return res.TLS.PeerCertificates[0]
	}
	before := get()
	root.svid(t, dir, "billing", billing, time.Now().Add(2*time.Hour))
	now := time.Now()
	clock = func() time.Time { return now.Add(2 * time.Second) }
	defer func() { clock = time.Now }()
	if after := get(); after.SerialNumber.Cmp(before.SerialNumber) == 0 {
		t.Fatal("the server still presents the certificate it started with")
	}
}

func TestTheAuthenticatorKeepsToItsTrustDomainAndCallers(t *testing.T) {
	dir, root := t.TempDir(), newCA(t)
	auth := Authenticator{TrustDomain: "tradalab.local", Callers: map[string][]string{"/billing.v1.Billing/Charge": {people}}}
	srv := serve(t, root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour)), auth)
	other := root.svid(t, dir, "other", "spiffe://tradalab.local/ns/prod/sa/crawler", time.Now().Add(time.Hour))
	if _, err := call(t, other, "", srv.URL+"/billing.v1.Billing/Charge"); err == nil || !strings.Contains(err.Error(), "may not call") {
		t.Errorf("a caller not listed charged: %v", err)
	}
	if _, err := call(t, other, "", srv.URL+"/billing.v1.Billing/Get"); err != nil {
		t.Errorf("an unlisted procedure: %v", err)
	}
	foreign := root.svid(t, dir, "foreign", "spiffe://evil.example/sa/x", time.Now().Add(time.Hour))
	if _, err := call(t, foreign, "", srv.URL); err == nil || !strings.Contains(err.Error(), "outside trust domain") {
		t.Errorf("another trust domain: %v", err)
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{}); err != kernel.ErrNotMine {
		t.Errorf("no certificate: %v", err)
	}
	if _, err := (Authenticator{}).Authenticate(context.WithValue(context.Background(), peerKey{}, root.cert), kernel.Call{}); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Errorf("a certificate with no SPIFFE ID: %v", err)
	}
}

func TestMissingFilesFailAtStart(t *testing.T) {
	if _, err := (Files{Cert: "/nope.crt", Key: "/nope.key", CA: "/nope.pem"}).ServerTLS(); err == nil {
		t.Fatal("started with no certificate")
	}
}

func TestCaptureTrustsOnlyAPeerCertificateTheHandshakeVerified(t *testing.T) {
	root := newCA(t)
	leaf := root.cert
	var got *x509.Certificate
	h := Capture(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = r.Context().Value(peerKey{}).(*x509.Certificate)
	}))
	for name, c := range map[string]struct {
		state *tls.ConnectionState
		want  *x509.Certificate
	}{
		"no TLS":                        {nil, nil},
		"a peer certificate unverified": {&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}, nil},
		"a verified chain":              {&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, root.cert}}}, leaf},
	} {
		got = nil
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.TLS = c.state
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got != c.want {
			t.Errorf("%s: captured %v, want %v", name, got, c.want)
		}
	}
}

func TestTheTLSConfigAClientGetsOffersHTTP2(t *testing.T) {
	dir, root := t.TempDir(), newCA(t)
	cfg, err := root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour)).ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS, srv.EnableHTTP2 = cfg, true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ccfg, err := root.svid(t, dir, "people", people, time.Now().Add(time.Hour)).ClientTLS("")
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: ccfg, ForceAttemptHTTP2: true}}
	defer c.CloseIdleConnections()
	res, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.ProtoMajor != 2 {
		t.Fatalf("mTLS spoke %s, and a bidi stream or gRPC needs HTTP/2", res.Proto)
	}
}
