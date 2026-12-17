package web

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

const goodPassword = "correct horse battery staple"

func htpasswd(t *testing.T) string {
	t.Helper()
	bc, _ := bcrypt.GenerateFromPassword([]byte("hunter2"), bcrypt.MinCost)
	salt := []byte("0123456789abcdef")
	a2 := "$argon2id$v=19$m=8192,t=1,p=1$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(argon2.IDKey([]byte("swordfish"), salt, 1, 8192, 1, 32))
	f := filepath.Join(t.TempDir(), "htpasswd")
	if err := os.WriteFile(f, []byte("# team\nana:"+string(bc)+":admins+devs\nbo:"+a2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func basicSite(t *testing.T) *site {
	b, err := NewBasic(htpasswd(t))
	if err != nil {
		t.Fatal(err)
	}
	return newSite(t, Options{Htpasswd: b})
}

func localSite(t *testing.T, o Options) *site {
	o.Local = true
	return newSite(t, o)
}

func TestBcryptAndArgon2idBothSignIn(t *testing.T) {
	s := basicSite(t)
	if code, got := s.signIn(t, browserFor(t), "ana", "hunter2", "/keys"); code != 200 || got != "ana admins,devs pwd /keys" {
		t.Fatalf("bcrypt: %d %q", code, got)
	}
	if code, got := s.signIn(t, browserFor(t), "bo", "swordfish", "//evil.example"); code != 200 || got != "bo  pwd /" {
		t.Fatalf("argon2id: %d %q", code, got)
	}
	if _, err := NewBasic(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("started with no htpasswd file")
	}
	if err := s.srv.opts.Htpasswd.Create(context.Background(), identity.User{ID: "x", Login: "x"}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("the htpasswd store took a new user: %v", err)
	}
}

func TestAWrongPasswordAnUnknownNameAndADisabledUserLookTheSame(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	s.user(t, identity.User{Login: "cy", Disabled: true}, goodPassword)
	type answer struct {
		code int
		msg  string
	}
	var got []answer
	for _, try := range [][2]string{{"ana", "nope nope nope"}, {"zed", "nope nope nope"}, {"cy", goodPassword}} {
		code, page := s.signIn(t, browserFor(t), try[0], try[1], "")
		got = append(got, answer{code, alert(page)})
	}
	if got[0] != got[1] || got[1] != got[2] || got[0].code != http.StatusUnauthorized || got[0].msg != "Wrong user name or password." {
		t.Fatalf("the refusals differ: %+v", got)
	}
}

func TestThrottlingShowsTheWaitAndNeverLocksTheAccount(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	for range 5 {
		s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", "")
	}
	code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "")
	if code != http.StatusTooManyRequests || !strings.Contains(alert(page), "Try again in 1 second.") {
		t.Fatalf("during the wait: %d %q", code, alert(page))
	}
	for range 20 {
		s.clock.add(16 * time.Minute)
		s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", "")
	}
	s.clock.add(15*time.Minute + time.Second)
	if code, got := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != 200 || !strings.HasSuffix(got, " pwd /") {
		t.Fatalf("after many failures the right password waited at most 15 minutes, then: %d %q", code, got)
	}
	if code, _ := s.signIn(t, browserFor(t), "ana", "one typo here", "/"); code != http.StatusUnauthorized {
		t.Fatalf("one slip after a good sign-in made the account wait: %d", code)
	}
}

func TestTheFormNeedsItsCSRFTokenAndThisSite(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	read(t)(b.Get(s.URL + "/auth/login"))
	csrf := cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie))
	post := func(c *http.Client, origin, token string) int {
		req, _ := http.NewRequest("POST", s.URL+"/auth/login", strings.NewReader(url.Values{"username": {"ana"}, "password": {goodPassword}, "csrf": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		code, _ := read(t)(c.Do(req))
		return code
	}
	if code := post(b, "https://evil.example", csrf); code != http.StatusForbidden {
		t.Fatalf("another site with a good token: %d", code)
	}
	if code := post(browserFor(t), s.URL, csrf); code != http.StatusForbidden {
		t.Fatalf("no csrf cookie: %d", code)
	}
	if code := post(b, s.URL, "forged"); code != http.StatusForbidden {
		t.Fatalf("forged csrf: %d", code)
	}
}

func nullOriginLogin(t *testing.T) func(fetchSite, token string) int {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	read(t)(b.Get(s.URL + "/auth/login"))
	csrf := cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie))
	return func(fetchSite, token string) int {
		if token == "" {
			token = csrf
		}
		req, _ := http.NewRequest("POST", s.URL+"/auth/login", strings.NewReader(url.Values{"username": {"ana"}, "password": {goodPassword}, "csrf": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "null")
		if fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		code, _ := read(t)(b.Do(req))
		return code
	}
}

func TestAFormPostedWithANullOriginFromTheSameSiteIsAccepted(t *testing.T) {
	post := nullOriginLogin(t)
	if code := post("same-origin", ""); code != http.StatusSeeOther {
		t.Fatalf("a same-site form with Origin: null: %d", code)
	}
}

func TestACrossSitePostIsRefusedEvenWithANullOrigin(t *testing.T) {
	post := nullOriginLogin(t)
	for _, fetchSite := range []string{"cross-site", "same-site", "none", ""} {
		if code := post(fetchSite, ""); code != http.StatusForbidden {
			t.Errorf("Origin: null with Sec-Fetch-Site %q: %d", fetchSite, code)
		}
	}
	if code := post("same-origin", "forged"); code != http.StatusForbidden {
		t.Fatalf("Origin: null from the same site with a forged csrf: %d", code)
	}
}

func TestAuthPagesSendTheirReferrerOnlyToThisSite(t *testing.T) {
	s := localSite(t, Options{})
	res, err := browserFor(t).Get(s.URL + "/auth/login")
	_, page := body(t, res, err)
	if got := res.Header.Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("Referrer-Policy %q", got)
	}
	if strings.Contains(page, `name="referrer"`) {
		t.Fatal("a referrer meta tag overrides the header and makes the browser post Origin: null")
	}
	req, _ := http.NewRequest("GET", "/auth/callback?code=secret&state=x", nil)
	if got := (&Server{prefix: DefaultPrefix}).referrerPolicy(req); got != "no-referrer" {
		t.Fatalf("the callback carries the code in its URL but sends Referrer-Policy %q", got)
	}
}

func TestSigningInEndsTheSessionTheBrowserHadBefore(t *testing.T) {
	s := basicSite(t)
	b := browserFor(t)
	s.signIn(t, b, "ana", "hunter2", "/")
	first := cookie(b, s.URL, "/", NewCookies("scorix").Session(false))
	s.signIn(t, b, "ana", "hunter2", "/")
	if first == "" || live(s.sessions, first) {
		t.Fatalf("the earlier session %q still lives", first)
	}
}

func TestThePagesAllowOnlyTheirOwnStyleAndScriptAndAreNeverCached(t *testing.T) {
	s := localSite(t, Options{})
	for _, page := range []string{"/auth/login", "/auth/setup", "/auth/invite", "/auth/logout"} {
		res, err := http.Get(s.URL + page)
		code, html := body(t, res, err)
		h := res.Header
		if code != 200 || h.Get("Cache-Control") != "no-store" || !strings.HasPrefix(h.Get("Content-Security-Policy"), "default-src 'none'; style-src "+cspHash(pageStyle)) {
			t.Fatalf("%s: %d %v", page, code, h)
		}
		if !strings.Contains(html, "<style>"+pageStyle+"</style>") {
			t.Errorf("%s: the inline style is not byte for byte the hashed one", page)
		}
		if strings.Contains(html, "<script>") && !strings.Contains(html, "<script>"+fragmentScript+"</script>") {
			t.Errorf("%s: the inline script is not byte for byte the hashed one", page)
		}
	}
}

func TestTheLoginPageSpeaksTheBrowsersLanguageAndTheAppMayRewordIt(t *testing.T) {
	s := localSite(t, Options{Strings: map[string]map[string]string{"en": {"sign_in": "Enter"}}})
	get := func(lang string) string {
		req, _ := http.NewRequest("GET", s.URL+"/auth/login", nil)
		req.Header.Set("Accept-Language", lang)
		_, page := read(t)(http.DefaultClient.Do(req))
		return page
	}
	if page := get("vi-VN,vi;q=0.9,en;q=0.5"); !strings.Contains(page, `lang="vi"`) || !strings.Contains(page, "Tên đăng nhập") {
		t.Errorf("vi: %s", page)
	}
	if page := get("fr-FR, en;q=0.8"); !strings.Contains(page, `lang="en"`) || !strings.Contains(page, "<button>Enter</button>") {
		t.Errorf("en with an override: %s", page)
	}
	if page := get("en;q=0.2, vi;q=0.9"); !strings.Contains(page, `lang="vi"`) {
		t.Errorf("q-values: %s", page)
	}
}

func TestTheSetupLinkWorksOnceAndOnlyWhileNoUserExists(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	link, err := s.srv.FirstAdmin(ctx, "", "")
	token, ok := strings.CutPrefix(link, "/auth/setup#")
	if err != nil || !ok || token == "" {
		t.Fatalf("%q %v", link, err)
	}
	setup := func(tok, login string) (int, string) {
		return s.post(t, browserFor(t), "/auth/setup", url.Values{"token": {tok}, "login": {login}, "password": {goodPassword}, "repeat": {goodPassword}})
	}
	if code, _ := setup("not-the-token", "root"); code != http.StatusForbidden {
		t.Fatalf("a wrong token: %d", code)
	}
	if code, got := setup(token, "root"); code != 200 || !strings.HasSuffix(got, "  pwd /") {
		t.Fatalf("the link: %d %q", code, got)
	}
	root, err := s.dir.ByLogin(ctx, "root")
	if err != nil || !s.holdsAdmin(root) {
		t.Fatalf("the first user is not an admin: %+v %v", root, err)
	}
	if code, _ := setup(token, "again"); code != http.StatusForbidden {
		t.Fatalf("the link worked twice: %d", code)
	}
	if again, err := s.srv.FirstAdmin(ctx, "", ""); err != nil || again != "" {
		t.Fatalf("a link was issued with a user present: %q %v", again, err)
	}

	late := localSite(t, Options{})
	link, _ = late.srv.FirstAdmin(ctx, "", "")
	late.user(t, identity.User{Login: "made-elsewhere"}, goodPassword)
	if code, _ := late.post(t, browserFor(t), "/auth/setup", url.Values{"token": {strings.TrimPrefix(link, "/auth/setup#")}, "login": {"root"}, "password": {goodPassword}, "repeat": {goodPassword}}); code != http.StatusForbidden {
		t.Fatalf("the link worked once a user existed: %d", code)
	}

	slow := localSite(t, Options{})
	link, _ = slow.srv.FirstAdmin(ctx, "", "")
	slow.clock.add(setupLifetime)
	if code, _ := slow.post(t, browserFor(t), "/auth/setup", url.Values{"token": {strings.TrimPrefix(link, "/auth/setup#")}, "login": {"root"}, "password": {goodPassword}, "repeat": {goodPassword}}); code != http.StatusForbidden {
		t.Fatalf("the link worked after 30 minutes: %d", code)
	}
}

func TestTheFirstAdminMayComeFromAPasswordFile(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte(goodPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.srv.FirstAdmin(ctx, "root", ""); err == nil {
		t.Fatal("a login without a password file was taken")
	}
	if link, err := s.srv.FirstAdmin(ctx, "root", file); err != nil || link != "" {
		t.Fatalf("%q %v", link, err)
	}
	if code, got := s.signIn(t, browserFor(t), "root", goodPassword, "/"); code != 200 || !strings.HasSuffix(got, "  pwd /") {
		t.Fatalf("%d %q", code, got)
	}
	if root, err := s.dir.ByLogin(ctx, "root"); err != nil || !s.holdsAdmin(root) {
		t.Fatalf("the first admin holds no admin role: %v", err)
	}
}

func TestAnInviteCannotBeUsedTwiceOrAfterItExpires(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	acc := s.srv.Accounts()
	token, expires, err := acc.Invite(ctx, "bo", []string{"editor"})
	if err != nil || !expires.Equal(s.clock.at().Add(72*time.Hour)) {
		t.Fatalf("%v %v", expires, err)
	}
	accept := func(tok, pw string) (int, string) {
		return s.post(t, browserFor(t), "/auth/invite", url.Values{"token": {tok}, "password": {pw}, "repeat": {pw}})
	}
	if code, page := accept(token, "films+pic+galeries"); code != http.StatusBadRequest || !strings.Contains(alert(page), "most common") {
		t.Fatalf("a common password: %d %q", code, alert(page))
	}
	if code, got := accept(token, goodPassword); code != 200 || !strings.HasSuffix(got, "  pwd /") {
		t.Fatalf("the invite after a refused password: %d %q", code, got)
	}
	if bo, err := s.dir.ByLogin(ctx, "bo"); err != nil {
		t.Fatal(err)
	} else if roles, _ := acc.Roles(ctx, bo); len(roles) != 1 || roles[0] != "editor" {
		t.Fatalf("the invited user holds %v, want the invite's editor role", roles)
	}
	if code, page := accept(token, goodPassword); code != http.StatusForbidden || alert(page) == "" {
		t.Fatalf("the invite worked twice: %d", code)
	}
	late, _, err := acc.Invite(ctx, "cy", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.clock.add(72 * time.Hour)
	if code, _ := accept(late, goodPassword); code != http.StatusForbidden {
		t.Fatalf("the invite worked after 72 hours: %d", code)
	}
	if _, err := s.dir.ByLogin(ctx, "cy"); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("an expired invite made the account: %v", err)
	}
	if _, _, err := acc.Invite(ctx, "bo", nil); !errors.Is(err, identity.ErrLoginTaken) {
		t.Fatalf("an invite for a taken login: %v", err)
	}
}

func TestChangingThePasswordEndsEveryOtherSession(t *testing.T) {
	ctx := context.Background()
	stamps := &identity.UserStamps{}
	s := localSite(t, Options{Forget: stamps.Forget})
	stamps.Users = s.dir
	s.sessions.Stamps = stamps
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	here, there := browserFor(t), browserFor(t)
	s.signIn(t, here, "ana", goodPassword, "/")
	s.signIn(t, there, "ana", goodPassword, "/")
	mine, err := s.sessions.Get(ctx, cookie(here, s.URL, "/", NewCookies("scorix").Session(false)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.srv.Accounts().ChangePassword(ctx, ana.ID, "not the password", "a brand new passphrase", mine.Handle()); !errors.Is(err, identity.ErrSignInFailed) {
		t.Fatalf("a wrong current password: %v", err)
	}
	if err := s.srv.Accounts().ChangePassword(ctx, ana.ID, goodPassword, "a brand new passphrase", mine.Handle()); err != nil {
		t.Fatal(err)
	}
	if code, _ := read(t)(there.Get(s.URL + "/")); code != http.StatusUnauthorized {
		t.Fatalf("the other session outlived the change: %d", code)
	}
	if code, _ := read(t)(here.Get(s.URL + "/")); code != 200 {
		t.Fatalf("the session that changed it ended: %d", code)
	}
	after, _ := s.dir.Get(ctx, ana.ID)
	if after.Stamp == ana.Stamp {
		t.Fatal("the stamp did not change")
	}
	if code, _ := s.signIn(t, browserFor(t), "ana", "a brand new passphrase", "/"); code != 200 {
		t.Fatalf("the new password: %d", code)
	}
}

func TestAUserWhoMustChangeThePasswordGetsNoSessionUntilTheyDo(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana", MustChange: true}, goodPassword)
	b := browserFor(t)
	code, page := s.signIn(t, b, "ana", goodPassword, "/keys")
	if code != 200 || !strings.Contains(page, `action="/auth/password"`) || cookie(b, s.URL, "/", NewCookies("scorix").Session(false)) != "" {
		t.Fatalf("%d %s", code, page)
	}
	if code, _ := s.post(t, b, "/auth/password", url.Values{"password": {goodPassword}, "repeat": {"something else entirely"}}); code != http.StatusBadRequest {
		t.Fatalf("two different passwords: %d", code)
	}
	if code, got := s.post(t, b, "/auth/password", url.Values{"password": {"a brand new passphrase"}, "repeat": {"a brand new passphrase"}}); code != 200 || got != "" && !strings.HasSuffix(got, " pwd /keys") {
		t.Fatalf("%d %q", code, got)
	}
	if code, got := read(t)(b.Get(s.URL + "/keys")); code != 200 || !strings.HasSuffix(got, " pwd /keys") {
		t.Fatalf("after the change: %d %q", code, got)
	}
	if code, _ := s.post(t, browserFor(t), "/auth/password", url.Values{"password": {"x y z w v u t s"}, "repeat": {"x y z w v u t s"}}); code != http.StatusBadRequest {
		t.Fatalf("the change page without a pending sign-in: %d", code)
	}
}

func TestConfirmingThePasswordStartsANewSessionAndEndsTheOldOne(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	secret := cookie(b, s.URL, "/", NewCookies("scorix").Session(false))
	before, _ := s.sessions.Get(ctx, secret)
	s.clock.add(20 * time.Minute)
	if code, _ := s.post(t, b, "/auth/confirm", url.Values{"password": {"wrong wrong wrong"}, "next": {"/keys"}}); code != http.StatusUnauthorized {
		t.Fatalf("a wrong password: %d", code)
	}
	if code, got := s.post(t, b, "/auth/confirm", url.Values{"password": {goodPassword}, "next": {"/keys"}}); code != 200 || !strings.HasSuffix(got, "/keys") {
		t.Fatalf("%d %q", code, got)
	}
	if live(s.sessions, secret) {
		t.Fatal("the session from before the step-up is still live")
	}
	rotated := cookie(b, s.URL, "/", NewCookies("scorix").Session(false))
	after, err := s.sessions.Get(ctx, rotated)
	if rotated == secret || err != nil || after.Principal != before.Principal {
		t.Fatalf("the step-up did not hand over a new session: %v %+v", err, after.Principal)
	}
	if !after.Info.AuthTime.After(before.Info.AuthTime) || !after.Info.AuthTime.Equal(s.clock.at()) {
		t.Fatalf("auth time %v then %v", before.Info.AuthTime, after.Info.AuthTime)
	}
	if code, page := read(t)(browserFor(t).Get(s.URL + "/auth/confirm")); code != 200 || !strings.Contains(alert(page), "sign in first") && !strings.Contains(alert(page), "Please sign in") {
		t.Fatalf("no session: %d %q", code, alert(page))
	}
}

func TestAdminOnlyRefusesAnyoneElseLikeAWrongPassword(t *testing.T) {
	var s *site
	s = localSite(t, Options{LocalAllowed: func(u identity.User) bool { return s.holdsAdmin(u) }})
	s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	if code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != http.StatusUnauthorized || alert(page) != "Wrong user name or password." {
		t.Fatalf("a non-admin: %d %q", code, alert(page))
	}
	if code, _ := s.signIn(t, browserFor(t), "root", goodPassword, "/"); code != 200 {
		t.Fatalf("the admin: %d", code)
	}
}

func TestAnOIDCSignInNeverTakesOverALocalAccountWithTheSameEmail(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	s := localSite(t, Options{Providers: []Provider{p.provider()}})
	local := s.user(t, identity.User{Login: "ana@example.com", Email: "ana@example.com"}, goodPassword, testAdminRole)
	b := browserFor(t)
	code, got := read(t)(b.Get(s.URL + "/auth/login?provider=&next=/keys"))
	if code != 200 || !strings.Contains(got, `action="/auth/link"`) {
		t.Fatalf("%d %q", code, got)
	}
	if _, err := s.dir.BySource(ctx, "oidc:"+p.URL, "zitadel-ana"); !errors.Is(err, identity.ErrNoUser) {
		t.Fatalf("offering the link already linked or created: %v", err)
	}
	read(t)(b.Get(s.URL + "/auth/link/new"))
	if code, got = s.postHere(t, b, "/auth/link/new", url.Values{}); code != 200 {
		t.Fatalf("a separate account: %d %q", code, got)
	}
	id, _, _ := strings.Cut(got, " ")
	if id == local.ID {
		t.Fatal("the OIDC sign-in became the local account with the same email")
	}
	jit, err := s.dir.BySource(ctx, "oidc:"+p.URL, "zitadel-ana")
	if err != nil || jit.ID != id || jit.Source != "oidc:"+p.URL || s.holdsAdmin(jit) || jit.Login == local.Login {
		t.Fatalf("%+v %v", jit, err)
	}
	if code, got := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=&next=/")); code != 200 || !strings.HasPrefix(got, id+" ") {
		t.Fatalf("a second sign-in made another account: %q", got)
	}
	if n, _ := s.dir.Count(ctx); n != 2 {
		t.Fatalf("%d users", n)
	}
	if err := s.dir.Link(ctx, local.ID, "oidc:"+p.URL, "zitadel-ana"); !errors.Is(err, identity.ErrSourceTaken) {
		t.Fatalf("linking a subject another user holds: %v", err)
	}
	if _, err := s.srv.Accounts().Update(ctx, jit.ID, UserChange{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != http.StatusForbidden {
		t.Fatalf("a disabled OIDC user signed in: %d", code)
	}
}

func behind(proxies ...string) ClientIP {
	var c ClientIP
	for _, p := range proxies {
		c.Proxies = append(c.Proxies, netip.MustParsePrefix(p))
	}
	return c
}

func TestASpoofedForwardedForFromOutsideTheProxiesIsIgnored(t *testing.T) {
	c := behind("10.0.0.0/8", "192.168.1.1/32")
	req := func(peer string, xff ...string) *http.Request {
		r, _ := http.NewRequest("GET", "http://app/", nil)
		r.RemoteAddr = peer
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return r
	}
	for name, tc := range map[string]struct {
		r    *http.Request
		want string
	}{
		"outside the proxies": {req("203.0.113.9:4000", "10.9.9.9"), "203.0.113.9"},
		"from a proxy":        {req("10.1.2.3:4000", "198.51.100.1, 203.0.113.7"), "203.0.113.7"},
		"last header wins":    {req("192.168.1.1:4000", "1.1.1.1", "203.0.113.8"), "203.0.113.8"},
		"no header":           {req("10.1.2.3:4000"), "10.1.2.3"},
		"garbage hop":         {req("10.1.2.3:4000", "not-an-ip"), "10.1.2.3"},
	} {
		if got := c.Of(tc.r); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

func TestTheClientIPThrottlesButNeverSignsIn(t *testing.T) {
	s := localSite(t, Options{ClientIP: behind("127.0.0.0/8")})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	ctx := context.Background()
	for range 100 {
		if err := s.dir.Fail(ctx, identity.IPKey("203.0.113.5"), s.clock.at()); err != nil {
			t.Fatal(err)
		}
	}
	b := browserFor(t)
	read(t)(b.Get(s.URL + "/auth/login"))
	post := func(xff string) int {
		form := url.Values{"username": {"ana"}, "password": {goodPassword}, "csrf": {cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie))}}
		req, _ := http.NewRequest("POST", s.URL+"/auth/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", s.URL)
		req.Header.Set("X-Forwarded-For", xff)
		code, _ := read(t)(b.Do(req))
		return code
	}
	if code := post("203.0.113.5"); code != http.StatusTooManyRequests {
		t.Fatalf("the client behind the proxy was not throttled: %d", code)
	}
	if code := post("203.0.113.6"); code != 200 {
		t.Fatalf("another client behind the proxy: %d", code)
	}
	if _, err := s.sessions.Authenticator(NewCookies("scorix").FromCall).Authenticate(ctx, kernel.Call{Header: http.Header{"X-Forwarded-For": {"203.0.113.6"}}, Peer: "127.0.0.1:1"}); !errors.Is(err, kernel.ErrNotMine) {
		t.Fatalf("an address signed a call in: %v", err)
	}
}

func TestEveryAddressOfOneIPv6SlashSixtyFourSharesOneThrottle(t *testing.T) {
	s := localSite(t, Options{ClientIP: behind("127.0.0.0/8")})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	read(t)(b.Get(s.URL + "/auth/login"))
	post := func(login, xff string) int {
		form := url.Values{"username": {login}, "password": {"wrong wrong wrong"}, "csrf": {cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie))}}
		req, _ := http.NewRequest("POST", s.URL+"/auth/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", s.URL)
		req.Header.Set("X-Forwarded-For", xff)
		code, _ := read(t)(b.Do(req))
		return code
	}
	for i := range 100 {
		if code := post(fmt.Sprintf("nobody%d", i), fmt.Sprintf("2001:db8:1:2::%x", i+1)); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	if code := post("ana", "2001:db8:1:2:ffff:ffff:ffff:ffff"); code != http.StatusTooManyRequests {
		t.Fatalf("a fresh address in the same /64 was not throttled: %d", code)
	}
	if code := post("ana", "2001:db8:1:3::1"); code != http.StatusUnauthorized {
		t.Fatalf("the next /64 was throttled too: %d", code)
	}
}

func TestConcurrentPasswordGuessesCannotOutrunTheAccountThrottle(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	var (
		wg      sync.WaitGroup
		checked atomic.Int32
	)
	for range 30 {
		wg.Go(func() {
			if code, _ := s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", ""); code == http.StatusUnauthorized {
				checked.Add(1)
			}
		})
	}
	wg.Wait()
	if n := checked.Load(); n > 5 {
		t.Fatalf("%d of 30 concurrent guesses were checked, want at most the 5 free ones", n)
	}
}

func TestARoleNeedsABindingStoreAndIsNeverKeptOnTheUser(t *testing.T) {
	srv, err := New(Options{Sessions: identity.NewSessions(memory.NewSessions()), Local: true, Directory: memory.NewUsers(), AdminRole: testAdminRole})
	if err != nil {
		t.Fatal(err)
	}
	acc := srv.Accounts()
	ctx := context.Background()
	if _, err := acc.Create(ctx, identity.User{Login: "ana"}, "correct horse battery staple", []string{testAdminRole}); !errors.Is(err, ErrNoBindings) {
		t.Fatalf("create with a role = %v, want ErrNoBindings", err)
	}
	u, err := acc.Create(ctx, identity.User{Login: "bo", Attributes: map[string]any{"roles": []string{testAdminRole}}}, "correct horse battery staple", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.SetRoles(ctx, u, []string{testAdminRole}); !errors.Is(err, ErrNoBindings) {
		t.Fatalf("set roles = %v, want ErrNoBindings", err)
	}
	if held, err := acc.Holds(ctx, u, testAdminRole); err != nil || held {
		t.Fatalf("a roles attribute made the user an admin: %v %v", held, err)
	}
}
