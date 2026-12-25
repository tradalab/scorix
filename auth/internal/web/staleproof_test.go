package web

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
)

const newPassphrase = "a brand new passphrase for ana"

func accountChanges(s *site, id string) map[string]func(context.Context) error {
	acc := s.srv.Accounts()
	return map[string]func(context.Context) error{
		"password changed": func(ctx context.Context) error { return acc.ChangePassword(ctx, id, goodPassword, newPassphrase, "") },
		"email changed": func(ctx context.Context) error {
			_, err := acc.Update(ctx, id, UserChange{Email: new("ana@elsewhere.example")})
			return err
		},
	}
}

func TestAResetLinkEndsWhenThePasswordOrTheEmailChanges(t *testing.T) {
	for _, name := range []string{"password changed", "email changed"} {
		t.Run(name, func(t *testing.T) {
			s, _, box := magicSite(t)
			ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
			s.forgot(t, "ana")
			link := resetLink.FindStringSubmatch(box.next(t).text)
			if err := accountChanges(s, ana.ID)[name](context.Background()); err != nil {
				t.Fatal(err)
			}
			if code, page := s.reset(t, browserFor(t), link[1], "somebody else's passphrase"); code != http.StatusForbidden {
				t.Fatalf("a link sent before the change still set the password: %d %q", code, alert(page))
			}
		})
	}
}

func TestAResetLinkSurvivesAChangeOfNameAlone(t *testing.T) {
	s, _, box := magicSite(t)
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	s.forgot(t, "ana")
	link := resetLink.FindStringSubmatch(box.next(t).text)
	if _, err := s.srv.Accounts().Update(context.Background(), ana.ID, UserChange{Name: new("Ana")}); err != nil {
		t.Fatal(err)
	}
	if code, page := s.reset(t, browserFor(t), link[1], newPassphrase); code != 200 {
		t.Fatalf("a new display name ended the link: %d %q", code, alert(page))
	}
}

func TestAMagicLinkAndItsCodeEndWhenThePasswordOrTheEmailChanges(t *testing.T) {
	for _, name := range []string{"password changed", "email changed"} {
		for _, way := range []string{"link", "code"} {
			t.Run(name+", "+way, func(t *testing.T) {
				s, _, box := magicSite(t)
				ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
				b := browserFor(t)
				s.askMagic(t, b, "ana")
				text := box.next(t).text
				if err := accountChanges(s, ana.ID)[name](context.Background()); err != nil {
					t.Fatal(err)
				}
				form := url.Values{"token": {magicLink.FindStringSubmatch(text)[1]}}
				if way == "code" {
					form = url.Values{"code": {magicCode.FindStringSubmatch(text)[1]}}
				}
				if code, page := s.postHere(t, b, "/auth/magic", form); code != http.StatusForbidden {
					t.Fatalf("a %s sent before the change: %d %q", way, code, alert(page))
				}
				if _, ok := s.session(t, b); ok {
					t.Fatalf("a %s sent before the change opened a session", way)
				}
			})
		}
	}
}
