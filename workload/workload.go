// Package workload gives a service an identity from its X.509-SVID: mTLS from certificate
// files that are read again when they change, and the caller's SPIFFE ID as its Principal.
package workload

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

// Files are PEM files a SPIFFE helper, cert-manager or a mesh keeps current: this service's
// certificate chain and key, and the bundle of CAs its peers are signed by.
type Files struct {
	Cert, Key, CA string
}

type material struct {
	cert  tls.Certificate
	roots *x509.CertPool
	stamp string
}

type source struct {
	files Files
	mu    sync.Mutex
	cur   *material
	read  time.Time
}

func (f Files) source() (*source, error) {
	s := &source{files: f}
	if _, err := s.get(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *source) stamp() string {
	var b strings.Builder
	for _, p := range []string{s.files.Cert, s.files.Key, s.files.CA} {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%d/%d;", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	return b.String()
}

func (s *source) get() (*material, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := clock()
	if s.cur != nil && now.Sub(s.read) < time.Second {
		return s.cur, nil
	}
	s.read = now
	stamp := s.stamp()
	if s.cur != nil && stamp == s.cur.stamp {
		return s.cur, nil
	}
	cert, err := tls.LoadX509KeyPair(s.files.Cert, s.files.Key)
	if err != nil {
		if s.cur != nil {
			return s.cur, nil
		}
		return nil, fmt.Errorf("workload: certificate %s with key %s: %w", s.files.Cert, s.files.Key, err)
	}
	ca, err := os.ReadFile(s.files.CA)
	if err != nil {
		if s.cur != nil {
			return s.cur, nil
		}
		return nil, fmt.Errorf("workload: CA bundle: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		if s.cur != nil {
			return s.cur, nil
		}
		return nil, fmt.Errorf("workload: %s holds no PEM certificate", s.files.CA)
	}
	s.cur = &material{cert: cert, roots: roots, stamp: stamp}
	return s.cur, nil
}

func (s *source) verify(usage x509.ExtKeyUsage, want func(id string) error) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("workload: the peer sent no certificate")
		}
		certs := make([]*x509.Certificate, 0, len(raw))
		for _, r := range raw {
			c, err := x509.ParseCertificate(r)
			if err != nil {
				return err
			}
			certs = append(certs, c)
		}
		m, err := s.get()
		if err != nil {
			return err
		}
		mid := x509.NewCertPool()
		for _, c := range certs[1:] {
			mid.AddCert(c)
		}
		if _, err := certs[0].Verify(x509.VerifyOptions{Roots: m.roots, Intermediates: mid, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: clock()}); err != nil {
			return fmt.Errorf("workload: the peer's certificate: %w", err)
		}
		id, err := ID(certs[0])
		if err != nil {
			return err
		}
		if want != nil {
			return want(id)
		}
		return nil
	}
}

// ServerTLS asks every client for a certificate the CA bundle signed and that carries a SPIFFE
// ID; certificate and bundle are read again within a second of a file changing.
func (f Files) ServerTLS() (*tls.Config, error) {
	s, err := f.source()
	if err != nil {
		return nil, err
	}
	protos := []string{"h2", "http/1.1"}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: protos,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			m, err := s.get()
			if err != nil {
				return nil, err
			}
			return &tls.Config{
				MinVersion:            tls.VersionTLS12,
				NextProtos:            protos,
				Certificates:          []tls.Certificate{m.cert},
				ClientAuth:            tls.RequireAndVerifyClientCert,
				ClientCAs:             m.roots,
				Time:                  clock,
				VerifyPeerCertificate: spiffeLeaf,
			}, nil
		},
	}, nil
}

func spiffeLeaf(_ [][]byte, chains [][]*x509.Certificate) error {
	if len(chains) == 0 || len(chains[0]) == 0 {
		return errors.New("workload: the peer's certificate was not verified")
	}
	_, err := ID(chains[0][0])
	return err
}

// ClientTLS presents this service's certificate and accepts only a server the CA bundle signed
// whose SPIFFE ID is server; an empty server accepts any SPIFFE ID the bundle signed.
func (f Files) ClientTLS(server string) (*tls.Config, error) {
	s, err := f.source()
	if err != nil {
		return nil, err
	}
	var want func(string) error
	if server != "" {
		want = func(id string) error {
			if id != server {
				return fmt.Errorf("workload: the server is %s, not %s", id, server)
			}
			return nil
		}
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			m, err := s.get()
			if err != nil {
				return nil, err
			}
			return &m.cert, nil
		},
		VerifyPeerCertificate: s.verify(x509.ExtKeyUsageServerAuth, want),
	}, nil
}

// ID is the SPIFFE ID of an X.509-SVID: its one spiffe:// URI SAN.
func ID(c *x509.Certificate) (string, error) {
	var ids []string
	for _, u := range c.URIs {
		if u.Scheme == "spiffe" {
			ids = append(ids, u.String())
		}
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("workload: the certificate carries %d SPIFFE IDs, not one", len(ids))
	}
	return ids[0], nil
}

var clock = time.Now

type peerKey struct{}

// Capture keeps the TLS peer's leaf certificate in each request's context for Authenticator,
// only when the handshake verified it against a chain; an unverified certificate names no one.
func Capture(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 0 {
			r = r.WithContext(context.WithValue(r.Context(), peerKey{}, r.TLS.VerifiedChains[0][0]))
		}
		h.ServeHTTP(w, r)
	})
}

// Authenticator names a caller by the SPIFFE ID of its verified client certificate. TrustDomain
// bounds which IDs pass; Callers, when it lists a procedure, are the only IDs that may call it.
// A call with no client certificate is kernel.ErrNotMine.
type Authenticator struct {
	TrustDomain string
	Callers     map[string][]string
}

func (a Authenticator) Authenticate(ctx context.Context, call kernel.Call) (context.Context, error) {
	leaf, ok := ctx.Value(peerKey{}).(*x509.Certificate)
	if !ok {
		return nil, kernel.ErrNotMine
	}
	id, err := ID(leaf)
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnauthenticated, err)
	}
	if a.TrustDomain != "" && !strings.HasPrefix(id, "spiffe://"+a.TrustDomain+"/") {
		return nil, fault.Errorf(fault.CodeUnauthenticated, "%s is outside trust domain %s", id, a.TrustDomain)
	}
	if allowed, listed := a.Callers[call.Procedure]; listed && !slices.Contains(allowed, id) {
		return nil, fault.Errorf(fault.CodeDenied, "%s may not call %s", id, call.Procedure)
	}
	return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Service, ID: id}), nil
}
