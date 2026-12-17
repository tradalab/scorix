package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

var resetLink = regexp.MustCompile(`https://app\.example/auth/reset#([A-Za-z0-9_-]{43})`)

func (s *site) forgot(t *testing.T, login string) (int, string) {
	t.Helper()
	return s.post(t, browserFor(t), "/auth/forgot", url.Values{"login": {login}})
}

func (s *site) reset(t *testing.T, b *http.Client, token, pw string) (int, string) {
	t.Helper()
	return s.post(t, b, "/auth/reset", url.Values{"token": {token}, "password": {pw}, "repeat": {pw}})
}

func TestAPasswordResetLinkWorksOnceAndExpires(t *testing.T) {
	s, _, box := magicSite(t)
	s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	if code, _ := s.forgot(t, "ana@example.com"); code != 200 {
		t.Fatalf("asking for a reset: %d", code)
	}
	m := box.next(t)
	link := resetLink.FindStringSubmatch(m.text)
	if m.to != "ana@example.com" || link == nil || !strings.Contains(m.text, "30 minutes") {
		t.Fatalf("the reset email to %s: %q", m.to, m.text)
	}
	const fresh = "a brand new passphrase for ana"
	if code, page := s.reset(t, browserFor(t), link[1], "short"); code != http.StatusBadRequest || !strings.Contains(alert(page), "too short") {
		t.Fatalf("a password the policy refuses: %d %q", code, alert(page))
	}
	if code, page := s.reset(t, browserFor(t), link[1], fresh); code != 200 || !strings.Contains(page, "Sign in with the new password") {
		t.Fatalf("a refused password spent the link, or the reset failed: %d %q", code, alert(page))
	}
	if notice := box.next(t); notice.to != "ana@example.com" || !strings.Contains(notice.text, "password of your account was changed") || strings.Contains(notice.text, fresh) {
		t.Fatalf("the password-changed notice: %+v", notice)
	}
	if code, page := s.reset(t, browserFor(t), link[1], "yet another fine passphrase"); code != http.StatusForbidden || alert(page) != "This password reset link is no longer valid. Ask for a new one." {
		t.Fatalf("the link worked twice: %d %q", code, alert(page))
	}
	if code, _ := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != http.StatusUnauthorized {
		t.Fatalf("the old password still signs in: %d", code)
	}
	if code, _ := s.signIn(t, browserFor(t), "ana", fresh, "/"); code != 200 {
		t.Fatalf("the new password does not sign in: %d", code)
	}
	s.forgot(t, "ana")
	late := resetLink.FindStringSubmatch(box.next(t).text)
	s.clock.add(DefaultLifetimes.Reset)
	if code, _ := s.reset(t, browserFor(t), late[1], "too late a passphrase"); code != http.StatusForbidden {
		t.Fatalf("a link used after 30 minutes: %d", code)
	}
}

func TestTheForgotFormAnswersTheSameForUnknownAccounts(t *testing.T) {
	s, _, box := magicSite(t)
	s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	s.user(t, identity.User{Login: "nopass", Email: "nopass@example.com"}, "")
	s.user(t, identity.User{Login: "idp", Email: "idp@example.com", Source: "oidc:https://idp.example"}, "")
	off := s.user(t, identity.User{Login: "off", Email: "off@example.com"}, goodPassword)
	if _, err := s.srv.Accounts().Update(context.Background(), off.ID, UserChange{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	same := func(page string) string { return csrfValue.ReplaceAllString(page, "") }
	code, want := s.forgot(t, "ana")
	if code != 200 {
		t.Fatalf("a known account: %d", code)
	}
	box.next(t)
	for _, login := range []string{"ghost", "ghost@example.com", "nopass", "idp", "idp@example.com", "off"} {
		got, page := s.forgot(t, login)
		if got != code || same(page) != same(want) {
			t.Errorf("the answer for %q differs from a real account's: %d\n%s", login, got, page)
		}
	}
	box.none(t)
}

func TestAResetEndsEverySession(t *testing.T) {
	s, _, box := magicSite(t)
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	laptop, phone := browserFor(t), browserFor(t)
	for _, b := range []*http.Client{laptop, phone} {
		if code, _ := s.signIn(t, b, "ana", goodPassword, "/"); code != 200 {
			t.Fatalf("sign-in: %d", code)
		}
	}
	s.forgot(t, "ana")
	link := resetLink.FindStringSubmatch(box.next(t).text)
	reset := browserFor(t)
	if code, _ := s.reset(t, reset, link[1], "a brand new passphrase for ana"); code != 200 {
		t.Fatalf("reset: %d", code)
	}
	for name, b := range map[string]*http.Client{"laptop": laptop, "phone": phone} {
		if _, ok := s.session(t, b); ok {
			t.Errorf("the %s session outlived the reset", name)
		}
	}
	if _, ok := s.session(t, reset); ok {
		t.Error("the reset signed the browser in; it must go through the sign-in page, second factor and all")
	}
	if live, _ := s.sessions.Of(context.Background(), principalOf(ana.ID)); len(live) != 0 {
		t.Errorf("%d sessions left", len(live))
	}
}

func TestTheLoginPageOffersAResetOnlyWithAMailer(t *testing.T) {
	s, _, _ := magicSite(t)
	if _, page := read(t)(browserFor(t).Get(s.URL + "/auth/login")); !strings.Contains(page, `href="/auth/forgot"`) {
		t.Errorf("no reset link with a mailer:\n%s", page)
	}
	plain := localSite(t, Options{})
	if _, page := read(t)(browserFor(t).Get(plain.URL + "/auth/login")); strings.Contains(page, "/auth/forgot") {
		t.Error("a reset link without a mailer")
	}
	if code, _ := read(t)(browserFor(t).Get(plain.URL + "/auth/forgot")); code != http.StatusNotFound {
		t.Errorf("/auth/forgot without a mailer: %d", code)
	}
}

func TestTheResetPageLeaksNoReferrer(t *testing.T) {
	s, _, _ := magicSite(t)
	res, err := browserFor(t).Get(s.URL + "/auth/reset")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got := res.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
}

func TestResetLinksAreThrottledPerAccount(t *testing.T) {
	s, _, box := magicSite(t)
	s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	codes := []int{}
	for range 7 {
		code, _ := s.forgot(t, "ana")
		codes = append(codes, code)
	}
	if codes[len(codes)-1] != http.StatusTooManyRequests {
		t.Fatalf("seven reset requests in a row: %v", codes)
	}
	for range 5 {
		box.next(t)
	}
	box.none(t)
	s.clock.add(time.Hour)
	if code, _ := s.forgot(t, "ana"); code != 200 {
		t.Fatalf("after waiting: %d", code)
	}
}

func principalOf(id string) kernel.Principal { return kernel.Principal{Kind: kernel.User, ID: id} }
