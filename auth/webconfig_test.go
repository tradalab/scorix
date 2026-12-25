package auth

import (
	"errors"
	"strings"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity/password"
)

func TestASignInOptionThatWouldNotHoldStopsTheStartNamingItsVariable(t *testing.T) {
	idp := map[string]string{"SCORIX_WEB_OIDC_KC_ISSUER": "https://kc.example", "SCORIX_WEB_OIDC_KC_CLIENT_ID": "app"}
	for name, tc := range map[string]struct {
		set   map[string]string
		names string
	}{
		"approval without a directory": {map[string]string{"SCORIX_WEB_OIDC_KC_APPROVAL": "1"}, "SCORIX_WEB_OIDC_KC_APPROVAL"},
		"approval with one":            {map[string]string{"SCORIX_WEB_OIDC_KC_APPROVAL": "1", "SCORIX_WEB_LOCAL": "1"}, ""},
		"a flag that is not 1":         {map[string]string{"SCORIX_WEB_LOCAL": "1", "SCORIX_WEB_LOCAL_ADMIN_ONLY": "true"}, "SCORIX_WEB_LOCAL_ADMIN_ONLY"},
		"a misspelt provider variable": {map[string]string{"SCORIX_WEB_OIDC_KC_ALOWED_DOMAINS": "corp.example"}, "SCORIX_WEB_OIDC_KC_ALOWED_DOMAINS"},
	} {
		env := map[string]string{}
		var environ []string
		for _, m := range []map[string]string{idp, tc.set} {
			for k, v := range m {
				env[k] = v
				environ = append(environ, k+"="+v)
			}
		}
		_, err := webAuthFrom(func(k string) string { return env[k] }, environ)
		if tc.names == "" && err != nil || tc.names != "" && (err == nil || !strings.Contains(err.Error(), tc.names)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEmailTrustedReachesTheSignInPages(t *testing.T) {
	env := map[string]string{"SCORIX_WEB_OIDC_ISSUER": "https://idp.example", "SCORIX_WEB_OIDC_CLIENT_ID": "web", "SCORIX_WEB_OIDC_EMAIL_TRUSTED": "1"}
	c, err := webAuthFrom(func(k string) string { return env[k] }, nil)
	if err != nil || len(c.Providers) != 1 || !c.Providers[0].EmailTrusted || !c.webProviders()[0].Admit.EmailTrusted {
		t.Fatalf("%+v %v", c.Providers, err)
	}
}

func TestTwoProvidersWithoutADirectoryAreRefusedSinceTheirUsersCouldShareAName(t *testing.T) {
	two := []OIDCProvider{{Name: "corp", Issuer: "https://corp.example", ClientID: "app"}, {Name: "partner", Issuer: "https://partner.example", ClientID: "app"}}
	if err := (WebAuth{Providers: two}).validate(); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_LOCAL=1") {
		t.Errorf("two providers and no directory: %v", err)
	}
	if err := (WebAuth{Providers: two, Local: true}).validate(); err != nil {
		t.Errorf("two providers with a directory: %v", err)
	}
	if err := (WebAuth{Providers: two[:1]}).validate(); err != nil {
		t.Errorf("one provider: %v", err)
	}
}

func TestAPasswordMadeOfTheAppsOrTheOrganizationsNamesIsRefused(t *testing.T) {
	c, err := webAuthFrom(func(k string) string {
		return map[string]string{"SCORIX_WEB_LOCAL": "1", "SCORIX_WEB_PASSWORD_WORDS": "Tradalab, Ha Noi"}[k]
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := &appAuth{host: app.AuthHost{Title: "Redis Hub", Service: "redishub"}}
	policy := a.accountOptions(c).Policy
	for _, pw := range []string{"RedisHub-RedisHub-1", "tradalab hanoi 2026"} {
		if err := password.Check(pw, policy); !errors.Is(err, password.ErrPersonal) {
			t.Errorf("%q: %v, want it refused", pw, err)
		}
	}
	if err := password.Check(strongPassword, policy); err != nil {
		t.Errorf("a passphrase of other words: %v", err)
	}
}
