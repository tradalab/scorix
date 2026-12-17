package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/auth/identity/totp"
)

func TestAPendingSecondFactorEndsWhenTheUsersStampChanges(t *testing.T) {
	s, st := storesSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	secret := enrolTOTP(t, st, ana.ID)
	b := browserFor(t)
	if code, page := s.signIn(t, b, "ana", goodPassword, "/"); code != 200 || !strings.Contains(page, "Two-step verification") {
		t.Fatalf("sign in: %d %q", code, page)
	}
	if _, err := s.srv.Accounts().restamp(context.Background(), ana.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	code, page := s.postHere(t, b, "/auth/mfa", url.Values{"code": {totp.Code(secret, s.clock.at())}})
	if code != http.StatusBadRequest || alert(page) != "This step expired. Please sign in again." {
		t.Fatalf("a second factor after the stamp changed: %d %q", code, alert(page))
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a session began from a pending step older than the stamp")
	}
}

func TestAPendingPasswordChangeRefusesAUserDisabledMeanwhile(t *testing.T) {
	s := localSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana", MustChange: true}, goodPassword)
	b := browserFor(t)
	if code, page := s.signIn(t, b, "ana", goodPassword, "/"); code != 200 || !strings.Contains(page, `action="/auth/password"`) {
		t.Fatalf("sign in: %d %q", code, page)
	}
	ctx := context.Background()
	u, err := s.dir.Get(ctx, ana.ID)
	if err != nil {
		t.Fatal(err)
	}
	u.Disabled = true
	if err := s.dir.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	code, page := s.post(t, b, "/auth/password", url.Values{"password": {"a brand new passphrase"}, "repeat": {"a brand new passphrase"}})
	if code != http.StatusBadRequest || alert(page) != "This step expired. Please sign in again." {
		t.Fatalf("a disabled user changed the password: %d %q", code, alert(page))
	}
	phc, err := s.dir.Password(ctx, ana.ID)
	if err != nil {
		t.Fatal(err)
	}
	if same, _, _ := password.Verify(phc, "a brand new passphrase"); same {
		t.Fatal("the password of a disabled user was set")
	}
}

func TestAnEnrolmentFromASessionNeedsThatSessionStillLiveOnSubmit(t *testing.T) {
	s, st := storesSite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	res, err := b.Get(s.URL + "/auth/mfa/enroll?next=/keys")
	_, page := body(t, res, err)
	sec, tok := enrollSecret.FindStringSubmatch(page), enrollToken.FindStringSubmatch(page)
	if sec == nil || tok == nil {
		t.Fatalf("the enrol page: %q", page)
	}
	if _, err := s.sessions.EndSubject(context.Background(), principalOf(ana.ID)); err != nil {
		t.Fatal(err)
	}
	secret, err := totp.Decode(sec[1])
	if err != nil {
		t.Fatal(err)
	}
	code, _ := s.postHere(t, b, "/auth/mfa/enroll", url.Values{"enroll": {tok[1]}, "code": {totp.Code(secret, s.clock.at())}})
	if code != http.StatusUnauthorized {
		t.Fatalf("an enrolment whose session ended: %d", code)
	}
	if _, err := st.MFA.Factor(context.Background(), ana.ID, identity.FactorTOTP); err == nil {
		t.Fatal("a factor was kept for a session that had ended")
	}
}

func TestAnEnrolmentFromAPendingSignInNeedsThatStepStillValidOnSubmit(t *testing.T) {
	s, st := storesSite(t, Options{MFARequired: []string{testAdminRole}})
	root := s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	b := browserFor(t)
	_, page := s.signIn(t, b, "root", goodPassword, "/")
	sec, tok := enrollSecret.FindStringSubmatch(page), enrollToken.FindStringSubmatch(page)
	if sec == nil || tok == nil {
		t.Fatalf("the enrol page: %q", page)
	}
	if _, err := s.srv.Accounts().restamp(context.Background(), root.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	secret, err := totp.Decode(sec[1])
	if err != nil {
		t.Fatal(err)
	}
	code, _ := s.postHere(t, b, "/auth/mfa/enroll", url.Values{"enroll": {tok[1]}, "code": {totp.Code(secret, s.clock.at())}})
	if code != http.StatusUnauthorized {
		t.Fatalf("an enrolment whose pending sign-in went stale: %d", code)
	}
	if _, err := st.MFA.Factor(context.Background(), root.ID, identity.FactorTOTP); err == nil {
		t.Fatal("a factor was kept for a stale pending sign-in")
	}
}
