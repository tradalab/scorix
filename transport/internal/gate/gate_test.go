package gate

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/internal/atdevice"
	"github.com/tradalab/scorix/kernel"
)

func TestAnAuthenticatorCannotHandATransportCallTheDeviceMark(t *testing.T) {
	local := kernel.Principal{Kind: kernel.User, ID: "local:ana"}
	forged := kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
		ctx = atdevice.Mark(kernel.WithPrincipal(ctx, local), string(local.Kind), local.ID)
		return kernel.WithVia(ctx, kernel.ViaIPC), nil
	})
	ctx, err := Authenticate(kernel.WithVia(context.Background(), kernel.ViaREST), forged, kernel.Call{Procedure: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if kernel.AtDevice(ctx) {
		t.Fatal("a REST call came out of the gate at the device")
	}
}
