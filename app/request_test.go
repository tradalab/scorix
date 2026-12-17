package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tradalab/scorix/config"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
)

func accountApp(t *testing.T, opt Options) *App {
	t.Helper()
	opt.URL = "scorix://app/index.html"
	a, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	a.Command("accounts:get", func(_ context.Context, data json.RawMessage, _ ipc.Stream) (any, error) {
		var in struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(data, &in)
		return &redactpb.Account{Id: in.ID, Password: "hunter2"}, nil
	})
	a.Rule("accounts:get", kernel.Rule{Effect: kernel.EffectReadonly, Permission: "account.read"})
	return a
}

func TestTheGateSeesTheRequestOnEveryTransport(t *testing.T) {
	a := accountApp(t, Options{Policy: kernel.PolicyFunc(func(ctx context.Context, _ kernel.Principal, _ string) error {
		f, ok := kernel.RequestFrom(ctx)
		if !ok {
			return errors.New("no request at admit time")
		}
		if id, _ := f.Field("id"); id != "a1" {
			return errors.New("only a1 is yours, not " + id)
		}
		return nil
	})})
	ctx := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	if _, err := a.reg.Invoke(ctx, "accounts:get", json.RawMessage(`{"id":"a1"}`)); err != nil {
		t.Fatalf("a1: %v", err)
	}
	if _, err := a.reg.Invoke(ctx, "accounts:get", json.RawMessage(`{"id":"b2"}`)); fault.CodeOf(err) != fault.CodeDenied || !strings.Contains(err.Error(), "not b2") {
		t.Fatalf("b2: %v", err)
	}
}

func TestRevealSecretsInTheManifestLetsTheDesktopWindowSeeWriteOnlyFields(t *testing.T) {
	ctx := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	for _, reveal := range []bool{false, true} {
		a := accountApp(t, Options{Security: &config.SandboxConfig{RevealSecrets: reveal}})
		res, err := a.reg.Invoke(ctx, "accounts:get", json.RawMessage(`{"id":"a1"}`))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(res), "hunter2") != reveal || !strings.Contains(string(res), `"id":"a1"`) {
			t.Fatalf("reveal_secrets %v: %s", reveal, res)
		}
	}
}
