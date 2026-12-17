package auth

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func TestUnderACustomPolicyATokenIsLimitedOnlyByItsOwnAbilities(t *testing.T) {
	everyone := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Policy: everyone}, func(a *appAuth) {
		for _, name := range []string{"app:read", "app:write"} {
			a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
		}
		a.Rule("app:read", kernel.Rule{Permission: "app.read", Effect: kernel.EffectReadonly})
		a.Rule("app:write", kernel.Rule{Permission: "app.write", Effect: kernel.EffectMutating})
	})
	_, asAna := u.person(t, "ana")
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci", "abilities": []string{"app.read"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := u.bearer(t, made["token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ctx, "app:read", nil); err != nil {
		t.Fatalf("a token was cut down to roles the custom policy never asks about: %v", err)
	}
	if _, err := u.call(ctx, "app:write", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a token used a permission outside its abilities: %v", err)
	}
}
