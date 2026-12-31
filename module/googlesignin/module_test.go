package googlesignin

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/native"
)

func TestUnavailableWithoutHost(t *testing.T) {
	if _, err := SignIn(context.Background(), Request{ServerClientID: "web", Nonce: "n"}); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("SignIn err = %v, want code unavailable", err)
	}
	if err := SignOut(context.Background()); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("SignOut err = %v, want code unavailable", err)
	}
}

func TestASignInWithoutItsClientOrNonceIsRefusedBeforeTheHost(t *testing.T) {
	for _, r := range []Request{{Nonce: "n"}, {ServerClientID: "web"}, {ServerClientID: " ", Nonce: " "}} {
		if _, err := SignIn(context.Background(), r); fault.CodeOf(err) != fault.CodeInvalid {
			t.Errorf("%+v: err = %v, want code invalid", r, err)
		}
	}
}

func TestAHostWithoutThePluginIsUnavailableAndEveryOtherCodeIsKept(t *testing.T) {
	for code, want := range map[string]string{"no_plugin": fault.CodeUnavailable, "no_credential": CodeNoCredential, "canceled": fault.CodeCanceled} {
		if got := fault.CodeOf(mapErr(&native.Error{Plugin: "googlesignin", Method: "signIn", Code: code})); got != want {
			t.Errorf("host code %s became %q, want %q", code, got, want)
		}
	}
}
