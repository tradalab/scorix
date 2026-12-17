package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/totp"
)

func providerWith(p *idp, admit Admission, mfa AcceptedMFA) Provider {
	pr := p.provider()
	pr.Admit, pr.MFA = admit, mfa
	return pr
}

func TestAProvidersAcceptedAcrOrAmrGivesTheSessionTheAppsMFALevelAndNothingElseDoes(t *testing.T) {
	for name, tc := range map[string]struct {
		claims  jwt.MapClaims
		wantACR string
	}{
		"accepted amr":                    {jwt.MapClaims{"amr": []string{"pwd", "otp"}}, "mfa"},
		"accepted acr":                    {jwt.MapClaims{"acr": "gold", "amr": []string{"pwd"}}, "mfa"},
		"the apps own word is not enough": {jwt.MapClaims{"acr": "mfa", "amr": []string{"pwd", "mfa"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIdP(t)
			p.extra = tc.claims
			s := newSite(t, Options{MFAACR: "mfa", Providers: []Provider{providerWith(p, Admission{}, AcceptedMFA{ACR: []string{"gold"}, AMR: []string{"otp"}})}})
			b := browserFor(t)
			if code, _ := read(t)(b.Get(s.URL + "/auth/login")); code != 200 {
				t.Fatalf("sign-in: %d", code)
			}
			sess, ok := s.session(t, b)
			if !ok {
				t.Fatal("no session")
			}
			if sess.Info.Acr != tc.wantACR || sess.Info.Satisfies("mfa") != (tc.wantACR == "mfa") {
				t.Fatalf("acr %q amr %v, want acr %q", sess.Info.Acr, sess.Info.Amr, tc.wantACR)
			}
		})
	}
}

func TestAStepUpAsksTheProviderForItsOwnAcrValues(t *testing.T) {
	p := newIdP(t)
	s := newSite(t, Options{MFAACR: "mfa", Providers: []Provider{providerWith(p, Admission{}, AcceptedMFA{ACR: []string{"gold", "platinum"}})}})
	b := browserFor(t)
	b.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := b.Get(s.URL + "/auth/login?acr_values=mfa")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	if got := loc.Query().Get("acr_values"); got != "gold platinum" {
		t.Fatalf("acr_values = %q", got)
	}
}

func TestANewProviderUserOutsideTheAllowedGroupsOrDomainsIsNotCreated(t *testing.T) {
	for name, tc := range map[string]struct {
		admit  Admission
		claims jwt.MapClaims
		want   bool
	}{
		"group not allowed":                {Admission{AllowedGroups: []string{"staff"}}, nil, false},
		"group allowed":                    {Admission{AllowedGroups: []string{"staff", "admins"}}, nil, true},
		"domain not allowed":               {Admission{AllowedDomains: []string{"corp.example"}}, nil, false},
		"domain allowed":                   {Admission{AllowedDomains: []string{"Example.com"}}, jwt.MapClaims{"email_verified": true}, true},
		"domain allowed, string claim":     {Admission{AllowedDomains: []string{"example.com"}}, jwt.MapClaims{"email_verified": "true"}, true},
		"domain but unverified":            {Admission{AllowedDomains: []string{"example.com"}, EmailTrusted: true}, jwt.MapClaims{"email_verified": false}, false},
		"domain but the string false":      {Admission{AllowedDomains: []string{"example.com"}, EmailTrusted: true}, jwt.MapClaims{"email_verified": "false"}, false},
		"domain but the claim is missing":  {Admission{AllowedDomains: []string{"example.com"}}, nil, false},
		"domain, missing claim is trusted": {Admission{AllowedDomains: []string{"example.com"}, EmailTrusted: true}, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIdP(t)
			p.extra = tc.claims
			s := localSite(t, Options{Providers: []Provider{providerWith(p, tc.admit, AcceptedMFA{})}})
			code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider="))
			_, err := s.dir.BySource(context.Background(), oidcSource+p.URL, "zitadel-ana")
			if created := err == nil; created != tc.want || (code == 200) != tc.want {
				t.Fatalf("created %v with %d, want %v", created, code, tc.want)
			}
		})
	}
}

func TestApprovalCreatesTheProviderUserDisabledUntilAnAdministratorEnablesIt(t *testing.T) {
	p := newIdP(t)
	s := localSite(t, Options{Providers: []Provider{providerWith(p, Admission{Approval: true}, AcceptedMFA{})}})
	for range 2 {
		code, page := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider="))
		if code != http.StatusForbidden || !strings.Contains(page, "waiting for an administrator") {
			t.Fatalf("before approval: %d %q", code, alert(page))
		}
	}
	u, err := s.dir.BySource(context.Background(), oidcSource+p.URL, "zitadel-ana")
	if err != nil || !u.Disabled {
		t.Fatalf("user %+v %v, want it created disabled", u, err)
	}
	u.Disabled = false
	if err := s.dir.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != 200 {
		t.Fatalf("after approval: %d", code)
	}
}

func TestApprovalMarksTheProviderUserPendingAndEnablingItClearsThat(t *testing.T) {
	p := newIdP(t)
	s := localSite(t, Options{Providers: []Provider{providerWith(p, Admission{Approval: true}, AcceptedMFA{})}})
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != http.StatusForbidden {
		t.Fatalf("before approval: %d", code)
	}
	ctx := context.Background()
	u, err := s.dir.BySource(ctx, oidcSource+p.URL, "zitadel-ana")
	if err != nil || !u.Pending {
		t.Fatalf("user %+v %v, want it pending", u, err)
	}
	if _, err := s.srv.Accounts().Update(ctx, u.ID, UserChange{Disabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	if u, _ = s.dir.Get(ctx, u.ID); u.Pending {
		t.Fatal("an enabled user is still pending")
	}
	if _, err := s.srv.Accounts().Update(ctx, u.ID, UserChange{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	code, page := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider="))
	if u, _ = s.dir.Get(ctx, u.ID); u.Pending || strings.Contains(page, "waiting for an administrator") {
		t.Fatalf("an approved user disabled later reads as waiting for approval: %d %q", code, alert(page))
	}
}

func TestAProviderSignInLinksToALocalNamesakeOnlyAfterItsPasswordAndSecondFactor(t *testing.T) {
	p := newIdP(t)
	s, st := storesSite(t, Options{Providers: []Provider{p.provider()}})
	local := s.user(t, identity.User{Login: "ana@example.com"}, "correct horse battery")
	secret := enrolTOTP(t, st, local.ID)
	b := browserFor(t)
	code, page := read(t)(b.Get(s.URL + "/auth/login?provider="))
	if code != 200 || !strings.Contains(page, `action="/auth/link"`) || strings.Contains(page, `name="code"`) {
		t.Fatalf("no link offer: %d %q", code, page)
	}
	linked := func() bool {
		u, err := s.dir.BySource(context.Background(), oidcSource+p.URL, "zitadel-ana")
		return err == nil && u.ID == local.ID
	}
	if code, page := s.postHere(t, b, "/auth/link", url.Values{"password": {"guess"}}); code != http.StatusUnauthorized || strings.Contains(page, `name="code"`) || linked() {
		t.Fatalf("a wrong password: %d, linked %v", code, linked())
	}
	s.clock.add(31e9)
	if code, page := s.postHere(t, b, "/auth/link", url.Values{"password": {"correct horse battery"}}); code != 200 || !strings.Contains(page, `action="/auth/mfa"`) || linked() {
		t.Fatalf("the password alone: %d %q, linked %v", code, alert(page), linked())
	}
	if code, _ := s.postHere(t, b, "/auth/mfa", url.Values{"code": {"000000"}}); code != http.StatusUnauthorized || linked() {
		t.Fatalf("a wrong code: %d, linked %v", code, linked())
	}
	if users, _, _ := s.dir.List(context.Background(), identity.UserQuery{}); len(users) != 1 {
		t.Fatalf("a duplicate account was made: %d users", len(users))
	}
	s.clock.add(31e9)
	code, got := s.postHere(t, b, "/auth/mfa", url.Values{"code": {totp.Code(secret, s.clock.at())}})
	if code != 200 || !strings.HasPrefix(got, local.ID+" ") || !linked() {
		t.Fatalf("link: %d %q, linked %v", code, got, linked())
	}
	if code, got := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != 200 || !strings.HasPrefix(got, local.ID+" ") {
		t.Fatalf("the next provider sign-in: %d %q", code, got)
	}
}

func TestAProviderUserMayChooseASeparateAccountOverLinking(t *testing.T) {
	p := newIdP(t)
	s := localSite(t, Options{Providers: []Provider{p.provider()}})
	local := s.user(t, identity.User{Login: "ana@example.com"}, "correct horse battery")
	b := browserFor(t)
	read(t)(b.Get(s.URL + "/auth/login?provider="))
	read(t)(b.Get(s.URL + "/auth/link/new"))
	code, got := s.postHere(t, b, "/auth/link/new", url.Values{})
	u, err := s.dir.BySource(context.Background(), oidcSource+p.URL, "zitadel-ana")
	if code != 200 || err != nil || u.ID == local.ID || !strings.HasPrefix(got, u.ID+" ") {
		t.Fatalf("%d %q: %+v %v", code, got, u, err)
	}
}

func TestEachProviderReadsItsOwnAdmissionAndAcceptedMFAFromTheEnvironment(t *testing.T) {
	env := map[string]string{
		"SCORIX_WEB_OIDC_KC_ISSUER": "https://kc.example", "SCORIX_WEB_OIDC_KC_CLIENT_ID": "app",
		"SCORIX_WEB_OIDC_KC_ALLOWED_GROUPS": "Domain Admins, ops", "SCORIX_WEB_OIDC_KC_ALLOWED_DOMAINS": "corp.example corp2.example",
		"SCORIX_WEB_OIDC_KC_APPROVAL": "1", "SCORIX_WEB_OIDC_KC_EMAIL_TRUSTED": "1", "SCORIX_WEB_OIDC_KC_MFA_ACR": "gold", "SCORIX_WEB_OIDC_KC_MFA_AMR": "otp hwk",
	}
	var environ []string
	for k, v := range env {
		environ = append(environ, k+"="+v)
	}
	ps, err := ProvidersFromEnv(func(k string) string { return env[k] }, environ)
	if err != nil || len(ps) != 1 {
		t.Fatalf("%+v %v", ps, err)
	}
	a, m := ps[0].Admit, ps[0].MFA
	if strings.Join(a.AllowedGroups, ",") != "Domain Admins,ops" || strings.Join(a.AllowedDomains, ",") != "corp.example,corp2.example" || !a.Approval || !a.EmailTrusted ||
		strings.Join(m.ACR, ",") != "gold" || strings.Join(m.AMR, ",") != "otp,hwk" {
		t.Fatalf("%+v %+v", a, m)
	}
	env["SCORIX_WEB_OIDC_KC_APPROVAL"] = "yes"
	if _, err := ProvidersFromEnv(func(k string) string { return env[k] }, environ); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_OIDC_KC_APPROVAL") {
		t.Fatalf("APPROVAL=yes: %v", err)
	}
}

func TestSigningOutEverywhereEndsTheUsersOtherSessionsToo(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	first, second, other := browserFor(t), browserFor(t), browserFor(t)
	for _, b := range []*http.Client{first, second} {
		if code, _ := s.signIn(t, b, "ana", goodPassword, "/"); code != 200 {
			t.Fatalf("sign-in: %d", code)
		}
	}
	s.user(t, identity.User{Login: "bo"}, goodPassword)
	s.signIn(t, other, "bo", goodPassword, "/")
	read(t)(first.Get(s.URL + "/auth/logout"))
	s.postHere(t, first, "/auth/logout", url.Values{"everywhere": {"1"}})
	for name, b := range map[string]*http.Client{"this browser": first, "the other browser": second} {
		if code, _ := read(t)(b.Get(s.URL + "/")); code != http.StatusUnauthorized {
			t.Errorf("%s is still signed in: %d", name, code)
		}
	}
	if code, _ := read(t)(other.Get(s.URL + "/")); code != 200 {
		t.Fatalf("another user's session ended: %d", code)
	}
}
