package server

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/workload"
)

func TestAHandlerBehindTheServerSeesTheTLSPeersSPIFFEID(t *testing.T) {
	for _, log := range []bool{false, true} {
		opt := Options{}
		if log {
			opt.Log = slog.New(slog.DiscardHandler)
		}
		s := New(opt)
		s.Mount("/x", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, err := workload.Authenticator{}.Authenticate(r.Context(), kernel.Call{})
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			p, _ := kernel.PrincipalFrom(ctx)
			_, _ = io.WriteString(w, p.ID)
		}))
		id, _ := url.Parse("spiffe://tradalab.local/sa/people")
		req := httptest.NewRequest("GET", "/x", nil)
		leaf := &x509.Certificate{URIs: []*url.URL{id}}
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, req)
		if rec.Body.String() != id.String() {
			t.Errorf("log %v: %d %s", log, rec.Code, rec.Body)
		}
	}
}
