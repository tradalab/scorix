package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

func TestMaxAgeNeverAsksTheUserAtTheMachine(t *testing.T) {
	a := desktop(t, nil)
	a.Command("app:sudo", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
	a.Rule("app:sudo", kernel.Rule{MaxAge: time.Minute})
	a.Command("app:bio", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
	a.Rule("app:bio", kernel.Rule{MaxAge: time.Minute, Acr: AcrLocalBio})
	for _, via := range []kernel.Via{kernel.ViaIPC, kernel.ViaCLI} {
		ctx := caller(context.Background(), via, LocalPrincipal())
		if _, err := a.reg.Invoke(ctx, "app:sudo", nil); err != nil {
			t.Errorf("the person at the machine over %s was asked to sign in again: %v", via, err)
		}
		if _, err := a.reg.Invoke(ctx, "app:bio", nil); fault.CodeOf(err) != fault.CodeStepUp {
			t.Errorf("an acr rule over %s let the person at the machine through unconfirmed: %v", via, err)
		}
	}
	remote := caller(context.Background(), kernel.ViaWebSocket, LocalPrincipal())
	if _, err := a.reg.Invoke(remote, "app:sudo", nil); fault.CodeOf(err) != fault.CodeStepUp {
		t.Errorf("a browser tab was let through with no sign-in age: %v", err)
	}
}

func desktop(t *testing.T, pol kernel.Policy) *App {
	t.Helper()
	a, err := New(Options{URL: "scorix://app/index.html", Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	return a
}
