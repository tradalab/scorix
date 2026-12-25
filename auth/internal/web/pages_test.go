package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
)

func (s *site) postAt(t *testing.T, b *http.Client, prefix, page string, form url.Values) (int, string) {
	t.Helper()
	read(t)(b.Get(s.URL + prefix + page))
	form.Set("csrf", cookie(b, s.URL, prefix+"/", NewCookies("scorix").name(csrfCookie)))
	req, _ := http.NewRequest("POST", s.URL+prefix+page, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", s.URL)
	return read(t)(b.Do(req))
}

func TestTheAuthPagesLiveUnderAConfiguredPrefix(t *testing.T) {
	const prefix = "/account"
	box := &mailbox{sent: make(chan mail, 10)}
	s, _ := storesSite(t, Options{Prefix: prefix, Mailer: box, Origin: "https://app.example/"})
	s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	b := browserFor(t)

	code, page := read(t)(b.Get(s.URL + prefix + "/login"))
	if code != 200 || !strings.Contains(page, `action="/account/login"`) || strings.Contains(page, "/auth/") {
		t.Fatalf("the sign-in page under %s: %d %q", prefix, code, page)
	}
	csrf := NewCookies("scorix").name(csrfCookie)
	if cookie(b, s.URL, prefix+"/", csrf) == "" || cookie(b, s.URL, "/auth/", csrf) != "" {
		t.Fatalf("the CSRF cookie is not scoped to %s/", prefix)
	}
	if _, old := read(t)(b.Get(s.URL + "/auth/login")); strings.Contains(old, `name="password"`) {
		t.Fatal("the sign-in page still answers at /auth/login")
	}
	if code, got := s.postAt(t, b, prefix, "/login", url.Values{"username": {"ana"}, "password": {goodPassword}, "next": {"/keys"}}); code != 200 || !strings.HasSuffix(got, " pwd /keys") {
		t.Fatalf("signing in under %s: %d %q", prefix, code, got)
	}

	s.clock.add(10 * time.Minute)
	if _, page := read(t)(b.Get(s.URL + prefix + "/confirm?next=/keys")); !strings.Contains(page, `action="/account/confirm"`) {
		t.Fatalf("the confirm page: %q", page)
	}
	if code, got := s.postAt(t, b, prefix, "/confirm", url.Values{"password": {goodPassword}, "next": {"/keys"}}); code != 200 || !strings.HasSuffix(got, "/keys") {
		t.Fatalf("confirming under %s: %d %q", prefix, code, got)
	}

	if code, _ := s.postAt(t, browserFor(t), prefix, "/forgot", url.Values{"login": {"ana"}}); code != 200 {
		t.Fatalf("asking for a reset link: %d", code)
	}
	link := regexp.MustCompile(`https://app\.example/account/reset#([A-Za-z0-9_-]{43})`).FindStringSubmatch(box.next(t).text)
	if link == nil {
		t.Fatal("the reset link does not point under the prefix")
	}
	fresh := "a brand new passphrase for ana"
	if code, page := s.postAt(t, browserFor(t), prefix, "/reset", url.Values{"token": {link[1]}, "password": {fresh}, "repeat": {fresh}}); code != 200 || alert(page) != "" {
		t.Fatalf("the reset link under %s: %d %q", prefix, code, alert(page))
	}
	box.next(t)

	b = browserFor(t)
	s.postAt(t, b, prefix, "/login", url.Values{"username": {"ana"}, "password": {fresh}, "next": {"/"}})
	if _, page := read(t)(b.Get(s.URL + prefix + "/logout")); !strings.Contains(page, `action="/account/logout"`) {
		t.Fatalf("the sign-out page: %q", page)
	}
	if code, page := s.postAt(t, b, prefix, "/logout", url.Values{}); code != 200 || !strings.Contains(page, `action="/account/login"`) {
		t.Fatalf("signing out under %s: %d %q", prefix, code, page)
	}
	if code, _ := read(t)(b.Get(s.URL + "/")); code != http.StatusUnauthorized {
		t.Fatalf("still signed in after signing out: %d", code)
	}

	p := newIdP(t)
	o := newSite(t, Options{Prefix: prefix, Providers: []Provider{p.provider()}})
	starter := browserFor(t)
	var callback string
	starter.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Host == strings.TrimPrefix(o.URL, "http://") && callback == "" && strings.HasSuffix(req.URL.Path, "/callback") {
			callback = req.URL.Path
		}
		return nil
	}
	if code, got := read(t)(starter.Get(o.URL + prefix + "/login?next=/keys")); code != 200 || got != "ana@example.com admins pwd,mfa /keys" {
		t.Fatalf("an OIDC sign-in under %s: %d %q", prefix, code, got)
	}
	if callback != prefix+"/callback" {
		t.Fatalf("the provider returned to %q", callback)
	}
	if cookie(starter, o.URL, prefix+"/", NewCookies("scorix").name(loginCookie)) != "" {
		t.Fatal("the sign-in state cookie outlived the callback")
	}

	for _, bad := range []string{"auth", "/auth/", "//auth", "/a b", "/a/../b"} {
		if _, err := New(Options{Sessions: identity.NewSessions(memory.NewSessions()), Prefix: bad}); err == nil {
			t.Errorf("the prefix %q was taken", bad)
		}
	}
}

func TestAnAppSuppliedLocaleServesItsLanguage(t *testing.T) {
	locales := fstest.MapFS{
		"ja.json": {Data: []byte(`{"title_login": "サインイン", "sign_in": "ログイン"}`)},
		"en.json": {Data: []byte(`{"or": "or else"}`)},
	}
	s := localSite(t, Options{Locales: locales, Strings: map[string]map[string]string{"ja": {"sign_in": "入る"}}})
	get := func(lang string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", s.URL+"/auth/login", nil)
		req.Header.Set("Accept-Language", lang)
		res, err := browserFor(t).Do(req)
		_, page := body(t, res, err)
		return res, page
	}
	res, page := get("ja,en;q=0.5")
	if res.Header.Get("Content-Language") != "ja" || !strings.Contains(page, `<html lang="ja">`) || !strings.Contains(page, "<h1>サインイン</h1>") {
		t.Fatalf("Accept-Language ja: %s %q", res.Header.Get("Content-Language"), page)
	}
	if !strings.Contains(page, "<button>入る</button>") {
		t.Fatalf("Strings does not win over the app's locale: %q", page)
	}
	if !strings.Contains(page, "Password") {
		t.Fatalf("a key the app's locale lacks does not fall back to English: %q", page)
	}
	if _, page := get("vi"); !strings.Contains(page, `<html lang="vi">`) {
		t.Fatalf("the built-in vi is gone: %q", page)
	}
	if _, err := New(Options{Sessions: identity.NewSessions(memory.NewSessions()), Locales: fstest.MapFS{"ja.json": {Data: []byte(`{`)}}}); err == nil || !strings.Contains(err.Error(), "ja.json") {
		t.Fatalf("a broken locale file: %v", err)
	}
	if _, err := New(Options{Sessions: identity.NewSessions(memory.NewSessions()), Locales: fstest.MapFS{}}); err == nil {
		t.Fatal("locales holding no file were taken")
	}
}

var (
	cspStyle    = regexp.MustCompile(`style-src ('sha256-[^']+')`)
	cspImg      = regexp.MustCompile(`img-src ([^;]+);`)
	inlineStyle = regexp.MustCompile(`(?s)<style>(.*?)</style>`)
)

func TestPagesCarryTheAppsBrandingAndTheirCSPAllowsIt(t *testing.T) {
	brand := Brand{Title: "Acme Cache", LogoURL: "https://cdn.example/acme.svg", CSS: "main{border-top:4px solid #c00}"}
	s := localSite(t, Options{Brand: brand})
	res, err := browserFor(t).Get(s.URL + "/auth/login")
	_, page := body(t, res, err)
	csp := res.Header.Get("Content-Security-Policy")
	if !strings.Contains(page, `<title>Sign in - Acme Cache</title>`) || !strings.Contains(page, `<img src="https://cdn.example/acme.svg"`) || !strings.Contains(page, brand.CSS) {
		t.Fatalf("the page does not carry the brand: %q", page)
	}
	inline := inlineStyle.FindStringSubmatch(page)
	if m := cspStyle.FindStringSubmatch(csp); inline == nil || m == nil || m[1] != cspHash(inline[1]) {
		t.Fatalf("the CSP %q does not allow the inline style", csp)
	}
	if m := cspImg.FindStringSubmatch(csp); m == nil || m[1] != "data: https://cdn.example" {
		t.Fatalf("the CSP does not allow the logo: %q", csp)
	}
	plain := localSite(t, Options{})
	res, err = browserFor(t).Get(plain.URL + "/auth/login")
	body(t, res, err)
	if res.Header.Get("Content-Security-Policy") == csp {
		t.Fatal("a Server without the app's CSS sends the same CSP")
	}

	self := localSite(t, Options{Brand: Brand{LogoURL: "/logo.svg", Template: `<p>{{.Brand.LogoURL}} {{.Prefix}} {{.T.Get "sign_in"}} {{.Action}}</p>`}})
	res, err = browserFor(t).Get(self.URL + "/auth/login")
	_, page = body(t, res, err)
	if page != "<p>/logo.svg /auth Sign in /auth/login</p>" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "img-src data: 'self';") {
		t.Fatalf("the app's template: %q %q", page, res.Header.Get("Content-Security-Policy"))
	}

	for _, b := range []Brand{{LogoURL: "http://cdn.example/a.svg"}, {LogoURL: "javascript:alert(1)"}, {LogoURL: "//cdn.example/a.svg"}, {LogoURL: "data:image/png;base64,AA"},
		{Template: "{{.Nope"}, {CSS: "</style><script>"}} {
		if _, err := New(Options{Sessions: identity.NewSessions(memory.NewSessions()), Brand: b}); err == nil {
			t.Errorf("the brand %+v was taken", b)
		}
	}
}

type rewording struct {
	mu   sync.Mutex
	seen map[string]map[string]any
}

func (r *rewording) mail(_ context.Context, kind string, data map[string]any) (string, string, error) {
	r.mu.Lock()
	r.seen[kind] = data
	r.mu.Unlock()
	switch kind {
	case MailMagicLink:
		return "Acme: sign in", "Code " + data["code"].(string) + " or " + data["link"].(string), nil
	case MailPasswordReset:
		return "Acme: reset", "Go to " + data["link"].(string), nil
	case MailSecurityNotice:
		return "", "Acme noticed: " + data["change"].(string), nil
	}
	return "", "", errors.New("unknown kind " + kind)
}

func TestAnAppCanRewordEveryMail(t *testing.T) {
	words := &rewording{seen: map[string]map[string]any{}}
	box := &mailbox{sent: make(chan mail, 10)}
	s, _ := storesSite(t, Options{Mailer: box, Origin: "https://app.example/", Mail: words.mail})
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com", Name: "Ana"}, goodPassword)

	s.askMagic(t, browserFor(t), "ana")
	m := box.next(t)
	if m.subject != "Acme: sign in" || !magicLink.MatchString(m.text) || !strings.HasPrefix(m.text, "Code ") {
		t.Fatalf("the sign-in mail: %+v", m)
	}
	s.forgot(t, "ana")
	m = box.next(t)
	link := resetLink.FindStringSubmatch(m.text)
	if m.subject != "Acme: reset" || link == nil {
		t.Fatalf("the reset mail: %+v", m)
	}
	fresh := "a brand new passphrase for ana"
	s.reset(t, browserFor(t), link[1], fresh)
	m = box.next(t)
	if m.subject != "Your account security changed" || m.text != "Acme noticed: password" {
		t.Fatalf("the notice keeps the built-in subject and takes the app's text: %+v", m)
	}

	words.mu.Lock()
	magic, notice := words.seen[MailMagicLink], words.seen[MailSecurityNotice]
	words.mu.Unlock()
	if magic["user_id"] != ana.ID || magic["login"] != "ana" || magic["name"] != "Ana" || magic["email"] != "ana@example.com" || magic["lang"] != "en" ||
		magic["minutes"] != "5" || !strings.Contains(magic["text"].(string), "Open this link to sign in") || magic["subject"] != "Your sign-in link" {
		t.Fatalf("the sign-in mail's data: %v", magic)
	}
	if notice["change"] != "password" || notice["time"] == "" {
		t.Fatalf("the notice's data: %v", notice)
	}

	silent := &mailbox{sent: make(chan mail, 10)}
	q, _ := storesSite(t, Options{Mailer: silent, Origin: "https://app.example/", Mail: func(context.Context, string, map[string]any) (string, string, error) {
		return "", "", errors.New("not today")
	}})
	q.user(t, identity.User{Login: "bo", Email: "bo@example.com"}, goodPassword)
	q.askMagic(t, browserFor(t), "bo")
	silent.none(t)
}

func TestAnAcrStepUpConfirmsHereOnlyWithASecondFactor(t *testing.T) {
	s, st, _ := passkeySite(t, Options{MFAACR: "mfa"})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	ctx := context.Background()
	for _, c := range []struct {
		acr  string
		want bool
	}{{"", true}, {"mfa", false}} {
		if got, err := s.srv.Confirmable(ctx, ana.ID, c.acr); err != nil || got != c.want {
			t.Fatalf("a password-only user, acr %q: %v %v", c.acr, got, err)
		}
	}
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	storedPasskey(t, st, newAuthenticator(t), ana.ID, 0)
	for _, c := range []struct {
		acr  string
		want bool
	}{{"", true}, {"mfa", true}, {"urn:other", false}} {
		if got, err := s.srv.Confirmable(ctx, ana.ID, c.acr); err != nil || got != c.want {
			t.Fatalf("a user with a passkey, acr %q: %v %v", c.acr, got, err)
		}
	}
	_, page := read(t)(b.Get(s.URL + "/auth/confirm?acr=mfa&next=/keys"))
	if strings.Contains(page, `name="password"`) || !strings.Contains(page, `data-begin="/auth`+confirmPasskeyPath+`/begin"`) {
		t.Fatalf("a confirm for an acr offers the password, which cannot meet it: %q", page)
	}
}
