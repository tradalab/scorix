package auth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func TestAHandlerAsksTheSamePolicyTheGateDid(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	u.Command("app:exec", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		return nil, kernel.Can(ctx, app.PermUsersManage, kernel.Resource{Type: "console", ID: "c1"})
	})
	u.Rule("app:exec", kernel.Rule{})
	root := u.admin(t, "root")
	_, ana := u.person(t, "ana")
	if _, err := u.call(root, "app:exec", nil); err != nil {
		t.Fatalf("the admin: %v", err)
	}
	if _, err := u.call(ana, "app:exec", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a person without the role: %v, want denied", err)
	}
	if _, err := u.call(caller(context.Background(), kernel.ViaIPC, app.LocalPrincipal()), "app:exec", nil); err != nil {
		t.Fatalf("the desktop window, which the gate lets through: %v", err)
	}
}

func TestAStepUpFromAHandlerCarriesTheGatesLoginHint(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	u.Command("app:drop", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		return nil, kernel.RequireRecentSignIn(ctx, time.Minute)
	})
	u.Rule("app:drop", kernel.Rule{})
	_, fresh := u.person(t, "ana")
	if _, err := u.call(fresh, "app:drop", nil); err != nil {
		t.Fatalf("a fresh sign-in: %v", err)
	}
	stale := kernel.WithAuthInfo(fresh, kernel.AuthInfo{Amr: []string{"pwd"}, AuthTime: time.Now().Add(-time.Hour), Session: "x"})
	_, err := u.call(stale, "app:drop", nil)
	fe, ok := err.(*fault.Error)
	if !ok || fe.Code != fault.CodeStepUp || fe.Details["max_age"] != int64(60) || fe.Details["login"] != "/auth/confirm" {
		t.Fatalf("a stale sign-in: %#v", err)
	}
}

func TestAHandlerCheckHonoursTheTokensScopes(t *testing.T) {
	pol := docPolicy{allowed: map[string]bool{"d1": true}}
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Policy: pol}, func(a *appAuth) {
		a.Command("app:read", func(ctx context.Context, data json.RawMessage, _ ipc.Stream) (any, error) {
			var req struct{ Perm, Doc string }
			_ = json.Unmarshal(data, &req)
			return nil, kernel.Can(ctx, req.Perm, kernel.Resource{Type: "doc", ID: req.Doc})
		})
		a.Rule("app:read", kernel.Rule{Permission: "app.read", Effect: kernel.EffectReadonly})
	})
	_, asAna := u.person(t, "ana", app.DefaultAdminRole().Name)
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci", "abilities": []string{"app.read"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := u.bearer(t, made["token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ctx, "app:read", map[string]any{"Perm": "app.read", "Doc": "d1"}); err != nil {
		t.Fatalf("a check within the token's abilities: %v", err)
	}
	if _, err := u.call(ctx, "app:read", map[string]any{"Perm": "app.read", "Doc": "d2"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("the policy's per-resource answer was lost: %v", err)
	}
	if _, err := u.call(ctx, "app:read", map[string]any{"Perm": "app.write", "Doc": "d1"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a handler check outside the token's abilities: %v, want denied", err)
	}
	if _, err := u.call(asAna, "app:read", map[string]any{"Perm": "app.write", "Doc": "d1"}); err != nil {
		t.Fatalf("a session was held to a token's abilities: %v", err)
	}
}
