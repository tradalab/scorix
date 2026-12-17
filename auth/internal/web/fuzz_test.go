package web

import (
	"context"
	"net/http"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func FuzzOnlyTheIssuedSessionCookieSignsIn(f *testing.F) {
	s := identity.NewSessions(memory.NewSessions())
	id, err := s.Start(context.Background(), identity.Session{Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}})
	if err != nil {
		f.Fatal(err)
	}
	auth := s.Authenticator(NewCookies("scorix").FromCall)
	f.Add(NewCookies("scorix").Session(true) + "=" + id)
	f.Add(NewCookies("scorix").Session(false) + "=" + id[:len(id)-1])
	f.Add(NewCookies("scorix").Session(false) + "=; " + NewCookies("scorix").Session(true) + "=x")
	f.Add(`scorix_session="` + id + `"`)
	f.Fuzz(func(t *testing.T, header string) {
		_, err := auth.Authenticate(context.Background(), kernel.Call{Header: http.Header{"Cookie": {header}}})
		if err == nil && NewCookies("scorix").Secret(http.Header{"Cookie": {header}}, false) != id {
			t.Fatalf("cookie %q signed in without the session id", header)
		}
	})
}
