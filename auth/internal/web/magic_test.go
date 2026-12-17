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
)

type mail struct{ to, subject, text string }

type mailbox struct{ sent chan mail }

func (m *mailbox) Send(_ context.Context, to, subject, text string) error {
	m.sent <- mail{to, subject, text}
	return nil
}

func (m *mailbox) next(t *testing.T) mail {
	t.Helper()
	select {
	case got := <-m.sent:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no email was sent")
		return mail{}
	}
}

func (m *mailbox) none(t *testing.T) {
	t.Helper()
	select {
	case got := <-m.sent:
		t.Fatalf("an email went to %s", got.to)
	case <-time.After(100 * time.Millisecond):
	}
}

func magicSite(t *testing.T) (*site, identity.Stores, *mailbox) {
	t.Helper()
	box := &mailbox{sent: make(chan mail, 10)}
	s, st := storesSite(t, Options{Mailer: box, Origin: "https://app.example/"})
	return s, st, box
}

var (
	magicLink = regexp.MustCompile(`https://app\.example/auth/magic#([A-Za-z0-9_-]{43})`)
	magicCode = regexp.MustCompile(`sign-in page: ([0-9A-Z]{4}-[0-9A-Z]{4})`)
)

func (s *site) askMagic(t *testing.T, b *http.Client, login string) (int, string) {
	t.Helper()
	return s.post(t, b, "/auth/magic", url.Values{"login": {login}, "next": {"/keys"}})
}

func TestAMagicLinkWorksOnceAndExpires(t *testing.T) {
	s, _, box := magicSite(t)
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	if code, page := s.askMagic(t, browserFor(t), "ana@example.com"); code != 200 || !strings.Contains(page, `name="code"`) {
		t.Fatalf("asking for a link: %d %q", code, page)
	}
	m := box.next(t)
	link := magicLink.FindStringSubmatch(m.text)
	if m.to != "ana@example.com" || link == nil || magicCode.FindString(m.text) == "" {
		t.Fatalf("the email to %s: %q", m.to, m.text)
	}
	b := browserFor(t)
	code, got := s.post(t, b, "/auth/magic", url.Values{"token": {link[1]}})
	if code != 200 || got != ana.ID+"  mca /keys" {
		t.Fatalf("following the link: %d %q", code, got)
	}
	if sess, ok := s.session(t, b); !ok || sess.Info.Acr != "" {
		t.Fatalf("the session of a magic link: %+v %v, want no acr", sess.Info, ok)
	}
	if code, page := s.post(t, browserFor(t), "/auth/magic", url.Values{"token": {link[1]}}); code != http.StatusForbidden || alert(page) != "This sign-in link or code is no longer valid. Ask for a new one." {
		t.Fatalf("following the link again: %d %q", code, alert(page))
	}

	asker := browserFor(t)
	s.askMagic(t, asker, "ana")
	m = box.next(t)
	shown := magicCode.FindStringSubmatch(m.text)[1]
	if code, page := s.postHere(t, asker, "/auth/magic", url.Values{"code": {"0000-0000"}}); code != http.StatusUnauthorized || alert(page) != "The code is wrong or was already used." {
		t.Fatalf("a wrong code: %d %q", code, alert(page))
	}
	if code, got := s.postHere(t, asker, "/auth/magic", url.Values{"code": {strings.ToLower(shown)}}); code != 200 || got != ana.ID+"  mca /keys" {
		t.Fatalf("the emailed code: %d %q", code, got)
	}
	if code, _ := s.post(t, browserFor(t), "/auth/magic", url.Values{"token": {magicLink.FindStringSubmatch(m.text)[1]}}); code != http.StatusForbidden {
		t.Fatalf("the link of a code already used: %d", code)
	}

	s.askMagic(t, browserFor(t), "ana")
	m = box.next(t)
	s.clock.add(DefaultLifetimes.MagicLink + time.Second)
	if code, _ := s.post(t, browserFor(t), "/auth/magic", url.Values{"token": {magicLink.FindStringSubmatch(m.text)[1]}}); code != http.StatusForbidden {
		t.Fatalf("a link after 5 minutes: %d", code)
	}
}

func TestAMagicLinkNeverSatisfiesASecondFactor(t *testing.T) {
	s, st, box := magicSite(t)
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	enrolTOTP(t, st, ana.ID)
	s.askMagic(t, browserFor(t), "ana")
	link := magicLink.FindStringSubmatch(box.next(t).text)
	b := browserFor(t)
	code, page := s.post(t, b, "/auth/magic", url.Values{"token": {link[1]}})
	if code != 200 || !strings.Contains(page, "Two-step verification") {
		t.Fatalf("a magic link for a user with a second factor: %d %q", code, page)
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a magic link opened a session before the second factor")
	}
}

var csrfValue = regexp.MustCompile(`name="csrf" value="[^"]*"`)

func TestTheMagicLinkFormAnswersTheSameForUnknownEmails(t *testing.T) {
	s, _, box := magicSite(t)
	s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	s.user(t, identity.User{Login: "cy", Email: "cy@example.com", Disabled: true}, goodPassword)
	answer := func(login string) (int, string, []string) {
		b := browserFor(t)
		read(t)(b.Get(s.URL + "/auth/magic"))
		form := url.Values{"login": {login}, "csrf": {cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie))}}
		req, _ := http.NewRequest("POST", s.URL+"/auth/magic", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", s.URL)
		res, err := b.Do(req)
		code, page := body(t, res, err)
		var names []string
		for _, c := range res.Cookies() {
			names = append(names, c.Name)
		}
		return code, csrfValue.ReplaceAllString(page, ""), names
	}
	code, page, cookies := answer("ana@example.com")
	box.next(t)
	for _, login := range []string{"nobody@example.com", "nobody", "cy@example.com"} {
		c, p, k := answer(login)
		if c != code || p != page || strings.Join(k, ",") != strings.Join(cookies, ",") {
			t.Fatalf("%s got %d %v %q, a known email got %d %v %q", login, c, k, p, code, cookies, page)
		}
	}
	box.none(t)
}
