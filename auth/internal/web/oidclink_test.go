package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/totp"
	"github.com/tradalab/scorix/webreq"
)

const namesake = "ana@example.com"

func (s *site) linkedTo(p *idp, userID string) bool {
	u, err := s.dir.BySource(context.Background(), oidcSource+p.URL, "zitadel-ana")
	return err == nil && u.ID == userID
}

func (s *site) offered(t *testing.T) *http.Client {
	t.Helper()
	b := browserFor(t)
	if code, page := read(t)(b.Get(s.URL + "/auth/login?provider=")); code != 200 || !strings.Contains(page, `action="/auth/link"`) {
		t.Fatalf("no link offer: %d %q", code, alert(page))
	}
	return b
}

func TestEveryCookieTheCallbackSetsForTheNextPageIsLaxSoARedirectFromTheProviderCarriesIt(t *testing.T) {
	p := newIdP(t)
	for name, want := range map[string]string{"link": linkCookie, "session": ""} {
		s := localSite(t, Options{Providers: []Provider{p.provider()}})
		if name == "link" {
			s.user(t, identity.User{Login: namesake}, goodPassword)
		}
		names := NewCookies("scorix")
		want = names.name(want)
		if name == "session" {
			want = names.Session(false)
		}
		b, seen := browserFor(t), false
		b.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			if req.Response.Request.URL.Path != "/auth/callback" {
				return nil
			}
			for _, c := range req.Response.Cookies() {
				if c.MaxAge >= 0 && c.SameSite != http.SameSiteLaxMode {
					t.Errorf("%s: the callback set %s with SameSite %v", name, c.Name, c.SameSite)
				}
				seen = seen || c.Name == want && c.Value != ""
			}
			return nil
		}
		read(t)(b.Get(s.URL + "/auth/login?provider="))
		if !seen {
			t.Errorf("%s: the callback did not set %s", name, want)
		}
	}
}

func TestWithoutADirectoryEverySignInStaysInsideTheAllowedGroupsAndDomains(t *testing.T) {
	for name, tc := range map[string]struct {
		admit Admission
		want  int
	}{
		"group not allowed":  {Admission{AllowedGroups: []string{"staff"}}, http.StatusForbidden},
		"group allowed":      {Admission{AllowedGroups: []string{"admins"}}, http.StatusOK},
		"domain not allowed": {Admission{AllowedDomains: []string{"corp.example"}}, http.StatusForbidden},
		"domain allowed":     {Admission{AllowedDomains: []string{"example.com"}}, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIdP(t)
			p.extra = jwt.MapClaims{"email_verified": true}
			s := newSite(t, Options{Providers: []Provider{providerWith(p, tc.admit, AcceptedMFA{})}})
			b := browserFor(t)
			code, _ := read(t)(b.Get(s.URL + "/auth/login"))
			if _, in := s.session(t, b); code != tc.want || in != (tc.want == http.StatusOK) {
				t.Fatalf("%d, session %v, want %d", code, in, tc.want)
			}
		})
	}
}

func TestALinkRefusesEveryAccountAPasswordSignInRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		o     Options
		user  identity.User
		after func(*site, identity.User) error
	}{
		"local sign-in is not allowed": {o: Options{LocalAllowed: func(identity.User) bool { return false }}},
		"temporary password expired":   {o: Options{TempPasswordTTL: time.Minute}, user: identity.User{MustChange: true}, after: func(s *site, _ identity.User) error { s.clock.add(2 * time.Minute); return nil }},
		"account disabled meanwhile": {after: func(s *site, u identity.User) error {
			off := true
			_, err := s.srv.Accounts().Update(context.Background(), u.ID, UserChange{Disabled: &off})
			return err
		}},
		"account expired meanwhile": {after: func(s *site, u identity.User) error {
			at := s.clock.at().Add(time.Second)
			_, err := s.srv.Accounts().Update(context.Background(), u.ID, UserChange{ExpiresAt: &at})
			s.clock.add(2 * time.Second)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIdP(t)
			tc.o.Providers = []Provider{p.provider()}
			s := localSite(t, tc.o)
			tc.user.Login = namesake
			local := s.user(t, tc.user, goodPassword)
			b := s.offered(t)
			if tc.after != nil {
				if err := tc.after(s, local); err != nil {
					t.Fatal(err)
				}
			}
			code, _ := s.postHere(t, b, "/auth/link", url.Values{"password": {goodPassword}})
			if _, in := s.session(t, b); code != http.StatusUnauthorized || in || s.linkedTo(p, local.ID) {
				t.Fatalf("%d, session %v, linked %v", code, in, s.linkedTo(p, local.ID))
			}
		})
	}
}

func TestALinkWithATemporaryPasswordIsMadeOnlyAfterThePasswordIsChanged(t *testing.T) {
	p := newIdP(t)
	s := localSite(t, Options{Providers: []Provider{p.provider()}})
	local := s.user(t, identity.User{Login: namesake, MustChange: true}, goodPassword)
	b := s.offered(t)
	code, page := s.postHere(t, b, "/auth/link", url.Values{"password": {goodPassword}})
	if code != 200 || !strings.Contains(page, `action="/auth/password"`) || s.linkedTo(p, local.ID) {
		t.Fatalf("%d, linked %v before the password was changed", code, s.linkedTo(p, local.ID))
	}
	const own = "a password of her own choice"
	code, got := s.postHere(t, b, "/auth/password", url.Values{"password": {own}, "repeat": {own}})
	if code != 200 || !strings.HasPrefix(got, local.ID+" ") || !s.linkedTo(p, local.ID) {
		t.Fatalf("after the change: %d %q, linked %v", code, got, s.linkedTo(p, local.ID))
	}
}

func TestALinkProvedWithASecondFactorCarriesTheAppsMFALevel(t *testing.T) {
	p := newIdP(t)
	p.extra = jwt.MapClaims{"amr": []string{"pwd"}}
	s, st := storesSite(t, Options{MFAACR: "mfa", Providers: []Provider{p.provider()}})
	local := s.user(t, identity.User{Login: namesake}, goodPassword)
	secret := enrolTOTP(t, st, local.ID)
	b := s.offered(t)
	s.postHere(t, b, "/auth/link", url.Values{"password": {goodPassword}})
	s.postHere(t, b, "/auth/mfa", url.Values{"code": {totp.Code(secret, s.clock.at())}})
	sess, ok := s.session(t, b)
	if !ok || sess.Info.Acr != "mfa" || strings.Join(sess.Info.Amr, ",") != "pwd,otp" || sess.Subject != p.URL+" zitadel-ana" {
		t.Fatalf("session %v %+v of %q", ok, sess.Info, sess.Subject)
	}
}

func TestAnAccountWithAPasskeyOrARequiredEnrolmentLinksAfterThatStep(t *testing.T) {
	t.Run("passkey", func(t *testing.T) {
		p := newIdP(t)
		s, st, _ := passkeySite(t, Options{Providers: []Provider{p.provider()}})
		local := s.user(t, identity.User{Login: namesake}, goodPassword)
		key := newAuthenticator(t)
		storedPasskey(t, st, key, local.ID, 0)
		b := s.offered(t)
		s.postHere(t, b, "/auth/link", url.Values{"password": {goodPassword}})
		if s.linkedTo(p, local.ID) {
			t.Fatal("linked before the passkey")
		}
		key.count = 1
		if code, got := s.usePasskey(t, b, key, "/auth/mfa/passkey"); code != 200 || !s.linkedTo(p, local.ID) {
			t.Fatalf("%d %q, linked %v", code, got, s.linkedTo(p, local.ID))
		}
	})
	t.Run("enrolment", func(t *testing.T) {
		p := newIdP(t)
		s, _ := storesSite(t, Options{MFARequired: []string{testAdminRole}, Providers: []Provider{p.provider()}})
		local := s.user(t, identity.User{Login: namesake}, goodPassword, testAdminRole)
		b := s.offered(t)
		_, page := s.postHere(t, b, "/auth/link", url.Values{"password": {goodPassword}})
		if s.linkedTo(p, local.ID) {
			t.Fatal("linked before the enrolment")
		}
		secret, err := totp.Decode(enrollSecret.FindStringSubmatch(page)[1])
		if err != nil {
			t.Fatal(err)
		}
		code, page := s.postHere(t, b, "/auth/mfa/enroll", url.Values{"enroll": {enrollToken.FindStringSubmatch(page)[1]}, "code": {totp.Code(secret, s.clock.at())}})
		if code != 200 || !s.linkedTo(p, local.ID) {
			t.Fatalf("%d %q, linked %v", code, alert(page), s.linkedTo(p, local.ID))
		}
	})
}

func TestLinkingTellsTheOwnerAndNamesTheSourceInItsEvent(t *testing.T) {
	p := newIdP(t)
	log := &eventLog{}
	box := &mailbox{sent: make(chan mail, 4)}
	s, st := storesSite(t, Options{Hooks: log.hooks(), Mailer: box, Origin: "https://app.example", Providers: []Provider{p.provider()}})
	st.Notices = memory.NewNotices()
	s.srv.AttachStores(st, nil)
	local := s.user(t, identity.User{Login: namesake}, goodPassword)
	b := s.offered(t)
	s.postHere(t, b, "/auth/link", url.Values{"password": {goodPassword}})
	notices, _, err := st.Notices.Notices(context.Background(), identity.NoticeQuery{UserID: local.ID})
	if err != nil || len(notices) != 1 || notices[0].Kind != identity.NoticeCredential || notices[0].Data["change"] != "link" {
		t.Fatalf("notices %+v %v", notices, err)
	}
	if text := box.next(t).text; !strings.Contains(text, "linked to your account") {
		t.Fatalf("mail %q", text)
	}
	for _, e := range log.of(identity.EventUserUpdated) {
		if e.User == local.ID && e.Data["linked"] == oidcSource+p.URL && e.Data["subject"] == "zitadel-ana" {
			return
		}
	}
	t.Fatalf("events %+v", log.of(identity.EventUserUpdated))
}

func TestAProviderThatDoesNotConfirmAFreshSignInGetsAnErrorPageNotALoop(t *testing.T) {
	for name, stale := range map[string]bool{"no auth_time": false, "an old auth_time": true} {
		t.Run(name, func(t *testing.T) {
			p := newIdP(t)
			s, _, _ := passkeySite(t, Options{Providers: []Provider{p.provider()}})
			b := browserFor(t)
			if code, _ := read(t)(b.Get(s.URL + "/auth/login?provider=")); code != 200 {
				t.Fatalf("sign-in: %d", code)
			}
			if stale {
				p.extra = jwt.MapClaims{"auth_time": s.clock.at().Unix()}
			}
			s.clock.add(10 * time.Minute)
			before, _ := s.session(t, b)
			for _, page := range []string{"/auth/mfa/enroll", "/auth/passkey/register", "/auth/confirm?next=/keys"} {
				code, got := read(t)(b.Get(s.URL + page))
				if code != http.StatusForbidden || !strings.Contains(alert(got), "did not confirm a fresh sign-in") {
					t.Fatalf("%s: %d %q", page, code, alert(got))
				}
			}
			if now, ok := s.session(t, b); !ok || now.Handle() != before.Handle() {
				t.Fatal("the refused round trip ended the session")
			}
			p.extra = jwt.MapClaims{"auth_time": s.clock.at().Unix()}
			if code, got := read(t)(b.Get(s.URL + "/auth/mfa/enroll")); code != 200 || !strings.Contains(got, `name="enroll"`) {
				t.Fatalf("a confirmed sign-in: %d %q", code, alert(got))
			}
		})
	}
}

type lateUsers struct {
	*memory.Users
	blind int
}

func (d *lateUsers) BySource(ctx context.Context, source, subject string) (identity.User, error) {
	if d.blind > 0 {
		d.blind--
		return identity.User{}, identity.ErrNoUser
	}
	return d.Users.BySource(ctx, source, subject)
}

func TestTheLoserOfTwoFirstSignInsInApprovalModeAlsoSeesTheWaitingPage(t *testing.T) {
	p := newIdP(t)
	dir := &lateUsers{Users: memory.NewUsers()}
	s := localSite(t, Options{Directory: dir, Providers: []Provider{providerWith(p, Admission{Approval: true}, AcceptedMFA{})}})
	for range 2 {
		dir.blind = 1
		code, page := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider="))
		if code != http.StatusForbidden || !strings.Contains(page, "waiting for an administrator") {
			t.Fatalf("%d %q", code, alert(page))
		}
	}
}

func TestTheSameSiteCheckAndTheRedirectURLUseTheHostATrustedProxyNames(t *testing.T) {
	r, _ := http.NewRequest("POST", "http://app.internal:8080/auth/login", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Forwarded-Host", "app.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("Origin", "https://app.example")
	if want := webreq.Of(r).Host; want != "app.example" {
		t.Fatalf("webreq reads %q", want)
	}
	if !SameOrigin(r) || origin(r) != "https://app.example" {
		t.Fatalf("same origin %v, origin %s", SameOrigin(r), origin(r))
	}
	r.RemoteAddr = "203.0.113.9:5000"
	if SameOrigin(r) {
		t.Fatal("a host named by an untrusted peer passed the same-site check")
	}
}

func TestAMisspeltProviderVariableStopsTheStartNamingIt(t *testing.T) {
	base := map[string]string{"SCORIX_WEB_OIDC_ISSUER": "https://idp.example", "SCORIX_WEB_OIDC_CLIENT_ID": "web", "SCORIX_WEB_OIDC_MAX_AGE_DAYS": "30"}
	for _, bad := range []string{"", "SCORIX_WEB_OIDC_ALLOWED_GROUP", "SCORIX_WEB_OIDC_KC_ALLOWED_GROUPS", "SCORIX_WEB_OIDC_EMAIL_TRUSTED"} {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		if bad != "" {
			env[bad] = "yes"
		}
		var environ []string
		for k, v := range env {
			environ = append(environ, k+"="+v)
		}
		_, err := ProvidersFromEnv(func(k string) string { return env[k] }, environ)
		if bad == "" && err != nil || bad != "" && (err == nil || !strings.Contains(err.Error(), bad)) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
