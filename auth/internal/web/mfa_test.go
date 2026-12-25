package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/totp"
)

func storesSite(t *testing.T, o Options) (*site, identity.Stores) {
	t.Helper()
	s := localSite(t, o)
	teams := memory.NewTeams()
	st := identity.Stores{Teams: teams, Bindings: teams, MFA: memory.NewMFA(), Tokens: memory.NewTokens(), Audit: memory.NewAudit()}
	s.srv.AttachStores(st, nil)
	return s, st
}

func enrolTOTP(t *testing.T, st identity.Stores, userID string) []byte {
	t.Helper()
	secret, err := totp.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MFA.PutFactor(context.Background(), identity.Factor{UserID: userID, Kind: identity.FactorTOTP, Secret: secret}); err != nil {
		t.Fatal(err)
	}
	return secret
}

func (s *site) postHere(t *testing.T, b *http.Client, page string, form url.Values) (int, string) {
	t.Helper()
	form.Set("csrf", cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie)))
	req, _ := http.NewRequest("POST", s.URL+page, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", s.URL)
	return read(t)(b.Do(req))
}

func (s *site) session(t *testing.T, b *http.Client) (identity.Session, bool) {
	t.Helper()
	id := cookie(b, s.URL, "/", NewCookies("scorix").Session(false))
	if id == "" {
		return identity.Session{}, false
	}
	sess, err := s.sessions.Get(context.Background(), id)
	return sess, err == nil
}

func TestASignInWithMFAEnrolledNeedsTheSecondFactor(t *testing.T) {
	s, st := storesSite(t, Options{MFAACR: "mfa"})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	secret := enrolTOTP(t, st, ana.ID)
	b := browserFor(t)
	code, page := s.signIn(t, b, "ana", goodPassword, "/keys")
	if code != 200 || !strings.Contains(page, "Two-step verification") {
		t.Fatalf("the password alone did not ask for the second factor: %d %q", code, page)
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a session began before the second factor")
	}
	if code, page := s.postHere(t, b, "/auth/mfa", url.Values{"code": {"000000"}}); code != http.StatusUnauthorized || alert(page) != "The code is wrong or was already used." {
		t.Fatalf("a wrong code: %d %q", code, alert(page))
	}
	code, got := s.postHere(t, b, "/auth/mfa", url.Values{"code": {totp.Code(secret, s.clock.at())}})
	if code != 200 || got != ana.ID+"  pwd,otp /keys" {
		t.Fatalf("the right code: %d %q", code, got)
	}
	if sess, ok := s.session(t, b); !ok || sess.Info.Acr != "mfa" {
		t.Fatalf("the session after the second factor: %+v %v", sess.Info, ok)
	}
}

func TestARecoveryCodeWorksOnce(t *testing.T) {
	s, st := storesSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	enrolTOTP(t, st, ana.ID)
	codes, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MFA.SetRecoveryCodes(context.Background(), ana.ID, hashes); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{200, http.StatusUnauthorized} {
		b := browserFor(t)
		s.signIn(t, b, "ana", goodPassword, "/")
		if code, _ := s.postHere(t, b, "/auth/mfa", url.Values{"code": {strings.ToUpper(codes[0])}}); code != want {
			t.Fatalf("use %d of one recovery code: %d, want %d", i+1, code, want)
		}
	}
}

var (
	enrollSecret = regexp.MustCompile(`Secret: ([A-Z2-7]+)`)
	enrollToken  = regexp.MustCompile(`name="enroll" value="([^"]+)"`)
)

func TestMFARequiredRolesMustEnrolFirst(t *testing.T) {
	s, st := storesSite(t, Options{MFARequired: []string{testAdminRole}})
	root := s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	s.user(t, identity.User{Login: "ana"}, goodPassword)
	if code, got := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != 200 || !strings.HasSuffix(got, " pwd /") {
		t.Fatalf("a user outside the required roles was stopped: %d %q", code, got)
	}
	b := browserFor(t)
	code, page := s.signIn(t, b, "root", goodPassword, "/keys")
	sec, tok := enrollSecret.FindStringSubmatch(page), enrollToken.FindStringSubmatch(page)
	if code != 200 || sec == nil || tok == nil || !strings.Contains(page, `src="data:image/png;base64,`) {
		t.Fatalf("an admin without a second factor was not sent to enrol: %d %q", code, page)
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a session began before enrolment")
	}
	secret, err := totp.Decode(sec[1])
	if err != nil {
		t.Fatal(err)
	}
	code, page = s.postHere(t, b, "/auth/mfa/enroll", url.Values{"enroll": {tok[1]}, "code": {totp.Code(secret, s.clock.at())}})
	if code != 200 || strings.Count(page, "-") < 2*identity.RecoveryCodeCount || !strings.Contains(page, `href="/keys"`) {
		t.Fatalf("enrolment: %d %q", code, page)
	}
	sess, ok := s.session(t, b)
	if !ok || strings.Join(sess.Info.Amr, ",") != "pwd,otp" || sess.Principal.ID != root.ID {
		t.Fatalf("the session after enrolment: %+v %v", sess, ok)
	}
	if _, err := st.MFA.Factor(context.Background(), root.ID, identity.FactorTOTP); err != nil {
		t.Fatalf("the factor was not kept: %v", err)
	}
}

func TestAClaimGroupNeverJoinsAManualTeam(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	prov := p.provider()
	prov.GroupsClaim = "groups"
	s, st := storesSite(t, Options{Providers: []Provider{prov}})
	admins := identity.Team{ID: "t-admins", Name: "admins", Source: identity.TeamManual}
	ops := identity.Team{ID: "t-ops", Name: "ops", Source: identity.TeamManual}
	for _, team := range []identity.Team{admins, ops} {
		if err := st.Teams.CreateTeam(ctx, team); err != nil {
			t.Fatal(err)
		}
	}
	p.extra = jwt.MapClaims{"groups": []string{"admins", "devs"}}
	code, got := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=&next=/"))
	if code != 200 {
		t.Fatalf("%d %q", code, got)
	}
	ana, _, _ := strings.Cut(got, " ")
	if err := st.Teams.AddMember(ctx, ops.ID, ana, identity.TeamManual); err != nil {
		t.Fatal(err)
	}
	names := func() string {
		teams, err := st.Teams.TeamsOf(ctx, ana)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, team := range teams {
			out = append(out, team.Name+":"+string(team.Source))
		}
		return strings.Join(out, ",")
	}
	if got := names(); got != "devs:claim,ops:manual" {
		t.Fatalf("after the first sign-in: %s", got)
	}
	p.extra = jwt.MapClaims{"groups": []string{"admins"}}
	if code, _ := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=&next=/")); code != 200 {
		t.Fatalf("second sign-in: %d", code)
	}
	if got := names(); got != "ops:manual" {
		t.Fatalf("a claim group joined a manual team or a manual membership was dropped: %s", got)
	}
}

func TestReplacingTheAuthenticatorFromASessionNeedsARecentSignIn(t *testing.T) {
	s, st := storesSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	old := enrolTOTP(t, st, ana.ID)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	s.postHere(t, b, "/auth/mfa", url.Values{"code": {totp.Code(old, s.clock.at())}})
	if _, ok := s.session(t, b); !ok {
		t.Fatal("ana did not sign in")
	}
	s.clock.add(6 * time.Minute)
	res, err := b.Get(s.URL + "/auth/mfa/enroll?next=/keys")
	code, page := body(t, res, err)
	if code != 200 || res.Request.URL.Path != "/auth/confirm" || enrollToken.MatchString(page) {
		t.Fatalf("the enrol page after 6 minutes: %d at %s", code, res.Request.URL)
	}
	if code, _ := s.post(t, b, "/auth/confirm", url.Values{"password": {goodPassword}, "code": {totp.Code(old, s.clock.at())}, "next": {"/auth/mfa/enroll?next=/keys"}}); code != 200 {
		t.Fatalf("confirming the password and the old code: %d", code)
	}
	res, err = b.Get(s.URL + "/auth/mfa/enroll?next=/keys")
	if code, page := body(t, res, err); code != 200 || !enrollToken.MatchString(page) {
		t.Fatalf("the enrol page right after confirming: %d at %s", code, res.Request.URL)
	}
}
