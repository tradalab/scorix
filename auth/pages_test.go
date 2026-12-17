package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func prefixedApp(t *testing.T) userApp {
	t.Helper()
	ao := Options{Pages: Pages{Prefix: "/account"}, Web: &WebAuth{Local: true, Providers: []OIDCProvider{{Issuer: "https://issuer.example", ClientID: "app"}}}}
	return bootWithAuth(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: docRoles, Superuser: "admin"}}, ao, func(a *appAuth) {
		for name, rule := range map[string]kernel.Rule{
			"keys:fresh":  {Effect: kernel.EffectReadonly, Permission: "doc.read", MaxAge: 5 * time.Minute},
			"keys:strong": {Effect: kernel.EffectReadonly, Permission: "doc.read", Acr: "mfa"},
		} {
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "ok", nil })
			a.Rule(name, rule)
		}
	})
}

func stepUpOf(t *testing.T, u userApp, ctx context.Context, name string) map[string]any {
	t.Helper()
	_, err := u.call(ctx, name, nil)
	fe, ok := errors.AsType[*fault.Error](err)
	if !ok || fe.Code != fault.CodeStepUp {
		t.Fatalf("%s: %v, want step_up_required", name, err)
	}
	return fe.Details
}

func TestTheModuleSendsPeopleToPagesUnderThePrefix(t *testing.T) {
	u := prefixedApp(t)
	root, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "root"}, strongPassword, []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	asRoot := kernel.WithAuthInfo(caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: root.ID}),
		kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now()})
	if me, err := u.call(asRoot, "sys:auth:me", nil); err != nil || me["signIn"] != "/account/login" {
		t.Fatalf("sys:auth:me = %v %v, want signIn under the prefix", me, err)
	}
	if me, err := u.call(fromWindow(), "sys:auth:me", nil); err != nil || me["signIn"] != "" {
		t.Fatalf("a window caller was told of a web sign-in page: %v %v", me, err)
	}
	inv, err := u.call(asRoot, "sys:auth:users:invite", map[string]any{"login": "bo"})
	if link, _ := inv["link"].(string); err != nil || !strings.HasPrefix(link, "/account/invite#") {
		t.Fatalf("invite = %v %v", inv, err)
	}
	req, _ := http.NewRequest("GET", u.ts.URL+"/keys?db=1", nil)
	req.Header.Set("Accept", "text/html")
	nav := u.browser(t)
	nav.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := nav.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusFound || loc != "/account/login?next=%2Fkeys%3Fdb%3D1" {
		t.Fatalf("a signed-out page = %d %q", res.StatusCode, loc)
	}
}

func TestAStepUpForAnAcrGoesToTheProviderUnlessTheUserCanMeetItHere(t *testing.T) {
	u := prefixedApp(t)
	ana, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "ana"}, strongPassword, []string{"viewer"})
	if err != nil {
		t.Fatal(err)
	}
	stale := kernel.WithAuthInfo(caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: ana.ID}),
		kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now().Add(-time.Hour)})
	if d := stepUpOf(t, u, stale, "keys:fresh"); d["login"] != "/account/confirm" || d["confirm"] != true {
		t.Fatalf("a stale sign-in of a user with a password: %v, want the confirm page", d)
	}
	if d := stepUpOf(t, u, stale, "keys:strong"); d["login"] != "/account/login?acr_values=mfa" || d["confirm"] != false {
		t.Fatalf("an acr a password cannot meet: %v, want the provider, not the confirm page", d)
	}
}
