package kernel

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/atdevice"
)

func TestAtTheDeviceAMaxAgeIsMetButAnAcrIsNot(t *testing.T) {
	rule := Rule{MaxAge: time.Minute}
	stale := AuthInfo{AuthTime: time.Now().Add(-time.Hour)}
	if _, err := rule.AdmitRequest(WithAuthInfo(context.Background(), stale), ana, PolicyFunc(nil)); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a stale sign-in elsewhere: %v, want step_up", err)
	}
	device := atDevice(WithAuthInfo(context.Background(), stale), ana, ViaIPC)
	if _, err := rule.AdmitRequest(device, ana, PolicyFunc(nil)); err != nil {
		t.Fatalf("the person at the machine was asked to sign in again: %v", err)
	}
	strong := Rule{MaxAge: time.Minute, Acr: "local-bio"}
	if _, err := strong.AdmitRequest(device, ana, PolicyFunc(nil)); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("an acr rule let the person at the machine through unconfirmed: %v", err)
	}
	if err := RequireRecentSignIn(device, time.Second); err != nil {
		t.Fatalf("RequireRecentSignIn asked the person at the machine: %v", err)
	}
}

func admitted(pol Policy) context.Context {
	ctx := WithPrincipal(context.Background(), ana)
	ctx, err := (Rule{}).AdmitRequest(ctx, ana, pol)
	if err != nil {
		panic(err)
	}
	return ctx
}

func TestAHandlerCanAskForAPermissionOnAResource(t *testing.T) {
	pol := &resourcePol{allowed: map[string]bool{"conn.exec connection:a": true, "conn.admin": true}}
	ctx := admitted(pol)
	if err := Can(ctx, "conn.exec", Resource{Type: "connection", ID: "a"}); err != nil {
		t.Fatalf("a granted resource: %v", err)
	}
	err := Can(ctx, "conn.exec", Resource{Type: "connection", ID: "b"})
	var fe *fault.Error
	if !errors.As(err, &fe) || fe.Code != fault.CodeDenied || fe.Details["permission"] != "conn.exec" {
		t.Fatalf("another resource: %#v, want denied naming the permission", err)
	}
	if err := Can(ctx, "conn.admin", Resource{}); err != nil {
		t.Fatalf("a permission with no resource: %v", err)
	}
	if !slices.Equal(pol.asked, []string{"on conn.exec connection:a", "on conn.exec connection:b", "allow conn.admin"}) {
		t.Fatalf("asked %v", pol.asked)
	}
	if err := Can(WithPrincipal(context.Background(), ana), "conn.exec", Resource{}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a named caller no policy admitted: %v, want denied", err)
	}
	if err := Can(context.Background(), "conn.exec", Resource{}); err != nil {
		t.Fatalf("an ungated in-process call: %v, want through as its gate let it", err)
	}
}

func TestAHandlerStepUpUsesTheGateRules(t *testing.T) {
	signedIn := func(ago time.Duration) context.Context {
		return WithPrincipal(WithAuthInfo(context.Background(), AuthInfo{AuthTime: time.Now().Add(-ago)}), ana)
	}
	if err := RequireRecentSignIn(signedIn(time.Second), time.Minute); err != nil {
		t.Fatalf("a fresh sign-in: %v", err)
	}
	err := RequireRecentSignIn(signedIn(time.Hour), time.Minute)
	gate := Rule{MaxAge: time.Minute}.admitAge(signedIn(time.Hour))
	var got, want *fault.Error
	if !errors.As(err, &got) || !errors.As(gate, &want) || got.Code != fault.CodeStepUp || got.Message != want.Message || got.Details["max_age"] != want.Details["max_age"] {
		t.Fatalf("handler %#v, gate %#v: want the same step_up", err, gate)
	}
	if err := RequireRecentSignIn(context.Background(), time.Minute); err != nil {
		t.Fatalf("an ungated in-process call: %v", err)
	}
}

func TestAListKeyedByAnotherFieldIsFilteredByThatField(t *testing.T) {
	type conn struct {
		ID           string `json:"id"`
		ConnectionID string `json:"connection_id"`
	}
	type conns struct {
		Items []conn `json:"items"`
	}
	res := &conns{Items: []conn{{"row1", "a"}, {"row2", "b"}, {"row3", "c"}}}
	rule := Rule{Permission: "conn.read", ResourceList: "connection", ListKey: "connection_id"}
	if err := rule.PostFilter(checked(), ana, onePolicy{[]string{"connection:a", "connection:c"}}, res); err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 2 || res.Items[0].ConnectionID != "a" || res.Items[1].ConnectionID != "c" {
		t.Fatalf("kept %+v, want a and c by connection_id", res.Items)
	}
	type keyless struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := rule.PostFilter(checked(), ana, onePolicy{}, &keyless{}); fault.CodeOf(err) != fault.CodeInternal {
		t.Fatalf("elements without the key: %v, want internal", err)
	}
}

func atDevice(ctx context.Context, p Principal, via Via) context.Context {
	return WithVia(WithPrincipal(atdevice.Mark(ctx, string(p.Kind), p.ID), p), via)
}

func TestTheDeviceMarkHoldsOnlyForItsPrincipalOverAWindowOrTheCommandLine(t *testing.T) {
	ana := Principal{Kind: User, ID: "local:ana"}
	for _, via := range []Via{ViaIPC, ViaCLI} {
		if !AtDevice(atDevice(context.Background(), ana, via)) {
			t.Errorf("%s: the marked principal is not at the device", via)
		}
	}
	for _, via := range []Via{ViaWebSocket, ViaConnect, ViaREST, ViaMCP, ViaWebhook, ViaInternal} {
		if AtDevice(atDevice(context.Background(), ana, via)) {
			t.Errorf("%s carried the device mark", via)
		}
	}
	marked := atDevice(context.Background(), ana, ViaIPC)
	if AtDevice(WithPrincipal(marked, Principal{Kind: User, ID: "bob"})) {
		t.Error("another principal on a marked call is at the device")
	}
	if AtDevice(atdevice.Clear(marked)) {
		t.Error("a cleared call is still at the device")
	}
	if AtDevice(WithAuthInfo(WithVia(WithPrincipal(context.Background(), ana), ViaIPC), AuthInfo{Acr: "x"})) {
		t.Error("a call no one marked is at the device")
	}
}
