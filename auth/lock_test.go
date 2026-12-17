package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestAWebStepUpPointsTheShellAtTheSignInPage(t *testing.T) {
	a, _ := ruledApp(t, app.Options{})
	login, err := web.New(web.Options{AdminRole: "admin", Sessions: identity.NewSessions(memory.NewSessions()), Providers: []web.Provider{{Issuer: "https://issuer.example", ClientID: "app"}}})
	if err != nil {
		t.Fatal(err)
	}
	withWeb(a, &webAuth{login: login})
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly, Acr: "mfa"})
	ctx := caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: "ana"})
	_, err = a.invoke(ctx, "keys:get", nil)
	fe, ok := errors.AsType[*fault.Error](err)
	if !ok || fe.Code != fault.CodeStepUp || fe.Details["login"] != "/auth/login?acr_values=mfa" {
		t.Fatalf("%v %+v", err, fe)
	}
	if _, err := a.invoke(fromWindow(), "keys:get", nil); err == nil {
		t.Fatal("a window caller met mfa")
	} else if fe, _ := errors.AsType[*fault.Error](err); fe.Details["login"] != nil {
		t.Fatalf("a window got a web login URL: %+v", fe.Details)
	}
}

func TestAPasswordSignInIsNotOfferedForAStepUpItCannotGive(t *testing.T) {
	a, _ := ruledApp(t, app.Options{})
	file := filepath.Join(t.TempDir(), "htpasswd")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	basic, err := web.NewBasic(file)
	if err != nil {
		t.Fatal(err)
	}
	login, err := web.New(web.Options{AdminRole: "admin", Sessions: identity.NewSessions(memory.NewSessions()), Htpasswd: basic})
	if err != nil {
		t.Fatal(err)
	}
	withWeb(a, &webAuth{login: login})
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly, Acr: "mfa"})
	ctx := caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: "ana"})
	_, err = a.invoke(ctx, "keys:get", nil)
	if fe, ok := errors.AsType[*fault.Error](err); !ok || fe.Code != fault.CodeStepUp || fe.Details["login"] != nil {
		t.Fatalf("%v %+v", err, fe)
	}
}
