package web

import (
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
)

func TestAFailedSignInForNoUserKeepsOnlyAHashOfTheTypedLogin(t *testing.T) {
	log := &eventLog{}
	s := localSite(t, Options{Hooks: log.hooks()})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	typed := "correct horse battery staple"
	s.signIn(t, browserFor(t), typed, "whatever", "/")
	s.signIn(t, browserFor(t), strings.ToUpper(typed), "whatever", "/")
	s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", "/")
	failed := log.of(identity.EventSignInFailed)
	if len(failed) != 3 {
		t.Fatalf("signin.failed = %+v", failed)
	}
	for _, e := range failed[:2] {
		if _, raw := e.Data["login"]; raw || e.User != "" {
			t.Fatalf("a sign-in for no user kept the typed login: %+v", e.Data)
		}
		if h, _ := e.Data["login_hash"].(string); len(h) != 16 || strings.Contains(h, typed) {
			t.Fatalf("login_hash = %v", e.Data["login_hash"])
		}
	}
	if failed[0].Data["login_hash"] != failed[1].Data["login_hash"] {
		t.Fatal("the same login typed twice hashed apart, so attempts cannot be told to go together")
	}
	if failed[2].User != ana.ID || failed[2].Data["login"] != "ana" {
		t.Fatalf("a failed sign-in of a known user: %+v", failed[2])
	}
}
