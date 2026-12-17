package web

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
)

func (l *eventLog) hooks() *identity.Hooks { return &identity.Hooks{Events: l.add} }

func (l *eventLog) of(typ string) []identity.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []identity.Event
	for _, e := range l.events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func TestAnExpiredAccountCannotSignInAndIsDisabled(t *testing.T) {
	ctx := context.Background()
	log := &eventLog{}
	s := localSite(t, Options{Hooks: log.hooks()})
	expires := s.clock.at().Add(time.Hour)
	ana := s.user(t, identity.User{Login: "ana", ExpiresAt: &expires}, goodPassword)
	if code, _ := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != 200 {
		t.Fatalf("before expiry: %d", code)
	}
	s.clock.add(time.Hour)
	_, wrong := s.signIn(t, browserFor(t), "ghost", goodPassword, "/")
	code, page := s.signIn(t, browserFor(t), "ana", goodPassword, "/")
	if code != http.StatusUnauthorized || alert(page) != alert(wrong) {
		t.Fatalf("an expired account: %d %q, want the wrong-password answer %q", code, alert(page), alert(wrong))
	}
	n, err := s.srv.Accounts().DisableInactive(ctx, 0)
	if err != nil || n != 1 {
		t.Fatalf("DisableInactive = %d %v, want 1", n, err)
	}
	got, _ := s.dir.Get(ctx, ana.ID)
	if !got.Disabled || got.Stamp == ana.Stamp {
		t.Fatalf("the expired account: disabled %v, stamp kept %v", got.Disabled, got.Stamp == ana.Stamp)
	}
	off := log.of(identity.EventUserDisabled)
	if len(off) != 1 || off[0].User != ana.ID || off[0].Data["reason"] != "expired" {
		t.Fatalf("user.disabled events: %+v", off)
	}
	if n, _ := s.srv.Accounts().DisableInactive(ctx, 0); n != 0 {
		t.Fatalf("a second run disabled %d more", n)
	}
}

func TestADormantAccountIsDisabledOnlyWhenTheOptionIsOn(t *testing.T) {
	ctx := context.Background()
	log := &eventLog{}
	s := localSite(t, Options{Hooks: log.hooks()})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	bo := s.user(t, identity.User{Login: "bo"}, goodPassword)
	bot := s.user(t, identity.User{Login: "bot", Kind: identity.Service}, "")
	s.clock.add(50 * 24 * time.Hour)
	if code, _ := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != 200 {
		t.Fatalf("sign-in: %d", code)
	}
	s.clock.add(50 * 24 * time.Hour)
	acc := s.srv.Accounts()
	if n, err := acc.DisableInactive(ctx, 0); err != nil || n != 0 {
		t.Fatalf("with the option off: %d %v, want 0", n, err)
	}
	if n, err := acc.DisableInactive(ctx, 90*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("with 90 days: %d %v, want only bo", n, err)
	}
	for _, c := range []struct {
		u    identity.User
		want bool
	}{{ana, false}, {bo, true}, {bot, false}} {
		if got, _ := s.dir.Get(ctx, c.u.ID); got.Disabled != c.want {
			t.Errorf("%s disabled = %v, want %v", c.u.Login, got.Disabled, c.want)
		}
	}
	if off := log.of(identity.EventUserDisabled); len(off) != 1 || off[0].User != bo.ID || off[0].Data["reason"] != "dormant" {
		t.Fatalf("user.disabled events: %+v", off)
	}
}

func TestEverySignInMovesLastSignIn(t *testing.T) {
	s := localSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	if got, _ := s.dir.Get(context.Background(), ana.ID); !got.LastSignIn.IsZero() {
		t.Fatal("a new user has a last sign-in")
	}
	s.clock.add(time.Hour)
	s.signIn(t, browserFor(t), "ana", goodPassword, "/")
	if got, _ := s.dir.Get(context.Background(), ana.ID); !got.LastSignIn.Equal(s.clock.at()) {
		t.Fatalf("last sign-in = %v, want %v", got.LastSignIn, s.clock.at())
	}
	s.clock.add(time.Hour)
	s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", "/")
	if got, _ := s.dir.Get(context.Background(), ana.ID); got.LastSignIn.Equal(s.clock.at()) {
		t.Fatal("a failed sign-in moved the last sign-in")
	}
}

func TestAFailedSignInIsAboutTheAccountButNotByIt(t *testing.T) {
	log := &eventLog{}
	s := localSite(t, Options{Hooks: log.hooks()})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", "/")
	failed := log.of(identity.EventSignInFailed)
	if len(failed) != 1 || failed[0].User != ana.ID || failed[0].Actor.ID != "" || failed[0].Data["user_agent"] == nil {
		t.Fatalf("signin.failed = %+v", failed)
	}
}

func TestOIDCClaimsWinAtEachSignInForTheProvidersUsers(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	p.extra = jwt.MapClaims{"name": "Ana", "email_verified": true, "locale": "vi_VN", "zoneinfo": "Asia/Ho_Chi_Minh"}
	s := localSite(t, Options{Providers: []Provider{p.provider()}})
	if code, got := read(t)(browserFor(t).Get(s.URL + "/auth/login?provider=")); code != 200 {
		t.Fatalf("%d %q", code, got)
	}
	u, err := s.dir.BySource(ctx, "oidc:"+p.URL, "zitadel-ana")
	if err != nil || u.Name != "Ana" || u.Email != "ana@example.com" || !u.EmailVerified || u.Locale != "vi-VN" || u.ZoneInfo != "Asia/Ho_Chi_Minh" || u.LastSignIn.IsZero() {
		t.Fatalf("the JIT user: %+v %v", u, err)
	}
	p.mu.Lock()
	p.extra = jwt.MapClaims{"name": "Ana N", "email": "ana@corp.example", "locale": "not a locale!", "zoneinfo": "Mars/Base"}
	p.mu.Unlock()
	read(t)(browserFor(t).Get(s.URL + "/auth/login?provider="))
	u, _ = s.dir.Get(ctx, u.ID)
	if u.Name != "Ana N" || u.Email != "ana@corp.example" || u.EmailVerified || u.Locale != "vi-VN" || u.ZoneInfo != "Asia/Ho_Chi_Minh" {
		t.Fatalf("after the IdP changed: %+v", u)
	}
	if _, err := s.srv.Accounts().UpdateProfile(ctx, u.ID, Profile{Name: ptr("Mine")}); !errors.Is(err, ErrProfileManaged) {
		t.Fatalf("a local edit of an IdP profile = %v, want ErrProfileManaged", err)
	}
}

func ptr(s string) *string { return &s }

func TestALocalUserEditsTheirProfileAndANewEmailIsUnverified(t *testing.T) {
	ctx := context.Background()
	s, _, box := magicSite(t)
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com", EmailVerified: true}, goodPassword)
	acc := s.srv.Accounts()
	if _, err := acc.UpdateProfile(ctx, ana.ID, Profile{Locale: ptr("klingon please")}); !errors.Is(err, identity.ErrBadLocale) {
		t.Fatalf("a bad locale = %v", err)
	}
	if _, err := acc.UpdateProfile(ctx, ana.ID, Profile{ZoneInfo: ptr("Mars/Base")}); !errors.Is(err, identity.ErrBadZone) {
		t.Fatalf("a bad zone = %v", err)
	}
	u, err := acc.UpdateProfile(ctx, ana.ID, Profile{Name: ptr("Ana"), Email: ptr("ana@new.example"), Locale: ptr("vi"), ZoneInfo: ptr("Asia/Ho_Chi_Minh")})
	if err != nil || u.Name != "Ana" || u.Email != "ana@new.example" || u.EmailVerified || u.Locale != "vi" || u.ZoneInfo != "Asia/Ho_Chi_Minh" || u.Stamp != ana.Stamp {
		t.Fatalf("UpdateProfile = %+v %v", u, err)
	}
	if m := box.next(t); m.to != "ana@example.com" || !strings.Contains(m.text, "email address of your account was changed") {
		t.Fatalf("the old address was not told: %+v", m)
	}
}

func TestThePagesSpeakTheUsersLocaleOverTheBrowsers(t *testing.T) {
	s := localSite(t, Options{})
	s.user(t, identity.User{Login: "ana", Locale: "vi-VN"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	req, _ := http.NewRequest("GET", s.URL+"/auth/logout", nil)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	res, err := b.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got := res.Header.Get("Content-Language"); got != "vi" {
		t.Fatalf("Content-Language = %q, want vi", got)
	}
	req, _ = http.NewRequest("GET", s.URL+"/auth/logout", nil)
	req.Header.Set("Accept-Language", "vi")
	res, err = browserFor(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got := res.Header.Get("Content-Language"); got != "vi" {
		t.Fatalf("with no user the browser decides: %q", got)
	}
}

func fakePwned(t *testing.T, breached string) *httptest.Server {
	t.Helper()
	sum := sha1.Sum([]byte(breached))
	d := strings.ToUpper(hex.EncodeToString(sum[:]))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/"+d[:5]) {
			_, _ = fmt.Fprintf(w, "%s:3861493\r\n", d[5:])
		}
		_, _ = fmt.Fprintf(w, "%s:0\r\n", strings.Repeat("F", 35))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestABreachedPasswordIsRefusedWhenTheCheckIsOn(t *testing.T) {
	const breached = "Tr0ub4dor&3 is breached"
	srv := fakePwned(t, breached)
	on := localSite(t, Options{Breaches: password.HIBP{URL: srv.URL + "/range/"}})
	if _, err := on.srv.Accounts().Create(context.Background(), identity.User{Login: "ana"}, breached, nil); !errors.Is(err, password.ErrBreached) {
		t.Fatalf("a breached password with the check on = %v, want ErrBreached", err)
	}
	if _, err := on.srv.Accounts().Create(context.Background(), identity.User{Login: "bo"}, goodPassword, nil); err != nil {
		t.Fatalf("an unbreached password = %v", err)
	}
	off := localSite(t, Options{})
	if _, err := off.srv.Accounts().Create(context.Background(), identity.User{Login: "ana"}, breached, nil); err != nil {
		t.Fatalf("with the check off = %v", err)
	}
	srv.Close()
	if _, err := on.srv.Accounts().Create(context.Background(), identity.User{Login: "cy"}, breached, nil); err != nil {
		t.Fatalf("an unreachable breach check must let the password through: %v", err)
	}
}

func TestACredentialChangeIsMailedWithoutTheSecret(t *testing.T) {
	ctx := context.Background()
	s, _, box := magicSite(t)
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com", Locale: "vi"}, goodPassword)
	acc := s.srv.Accounts()
	const fresh = "another fine passphrase"
	if _, err := acc.SetPassword(ctx, ana, fresh, false, ""); err != nil {
		t.Fatal(err)
	}
	m := box.next(t)
	if m.to != "ana@example.com" || !strings.Contains(m.text, "Mật khẩu tài khoản của bạn vừa được đổi") || strings.Contains(m.text, fresh) {
		t.Fatalf("the notice: %+v", m)
	}
	for _, c := range []struct {
		change func() error
		want   string
	}{
		{func() error { _, err := acc.FactorsChanged(ctx, ana, ""); return err }, "Xác minh hai bước"},
		{func() error {
			_, err := acc.PasskeysChanged(ctx, ana, "", PasskeyCreated, identity.Passkey{})
			return err
		}, "passkey"},
		{func() error { acc.NotifyChange(ctx, ana.ID, ChangedToken); return nil }, "token truy cập"},
	} {
		if err := c.change(); err != nil {
			t.Fatal(err)
		}
		if m := box.next(t); !strings.Contains(m.text, c.want) {
			t.Errorf("the notice lacks %q: %q", c.want, m.text)
		}
	}
	quiet := localSite(t, Options{})
	bo := quiet.user(t, identity.User{Login: "bo", Email: "bo@example.com"}, goodPassword)
	if _, err := quiet.srv.Accounts().SetPassword(ctx, bo, fresh, false, ""); err != nil {
		t.Fatalf("without a mailer a change still works: %v", err)
	}
}

func TestAnAdminMFAResetRemovesEveryFactorAndEndsEverySession(t *testing.T) {
	ctx := context.Background()
	s, st := storesSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	enrolTOTP(t, st, ana.ID)
	_, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MFA.SetRecoveryCodes(ctx, ana.ID, hashes); err != nil {
		t.Fatal(err)
	}
	if _, err := s.srv.Accounts().ResetMFA(ctx, ana); err != nil {
		t.Fatal(err)
	}
	if fs, _ := st.MFA.Factors(ctx, ana.ID); len(fs) != 0 {
		t.Fatalf("%d factors left", len(fs))
	}
	if codes, _ := st.MFA.RecoveryCodes(ctx, ana.ID); len(codes) != 0 {
		t.Fatalf("%d recovery codes left", len(codes))
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a session outlived the MFA reset")
	}
	if code, got := s.signIn(t, browserFor(t), "ana", goodPassword, "/keys"); code != 200 || !strings.HasSuffix(got, "pwd /keys") {
		t.Fatalf("sign-in after the reset still asks for a factor: %d %q", code, got)
	}
}

func TestClearThrottleLetsALockedOutUserTryAtOnce(t *testing.T) {
	s := localSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	for range 6 {
		s.signIn(t, browserFor(t), "ana", "wrong wrong wrong", "/")
	}
	if code, _ := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != http.StatusTooManyRequests {
		t.Fatalf("after six failures: %d, want 429", code)
	}
	if err := s.srv.Accounts().ClearThrottle(context.Background(), ana); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.signIn(t, browserFor(t), "ana", goodPassword, "/"); code != 200 {
		t.Fatalf("after ClearThrottle: %d", code)
	}
}
