package auth

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/authz/local"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
)

func TestTheExplainCommandSaysWhichGrantLetAUserAct(t *testing.T) {
	u := docApp(t, app.Authz{})
	root := u.admin(t, "root")
	ana, asAna := u.person(t, "ana")
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer",
		"resourceType": "doc", "resourceId": "1", "expiresAt": until.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	got, err := u.call(root, "sys:auth:explain", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "permission": "doc.read", "resourceType": "doc", "resourceId": "1"})
	want := map[string]any{"role": "viewer", "scope": "resource", "resource": "doc:1", "expires_at": until.Format(time.RFC3339)}
	if err != nil || got["allow"] != true || !reflect.DeepEqual(got["context"], want) {
		t.Fatalf("explain = %v %v, want allowed with %v", got, err, want)
	}
	got, err = u.call(root, "sys:auth:explain", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "permission": "doc.write", "resourceType": "doc", "resourceId": "1"})
	if err != nil || got["allow"] == true || got["reason"] == "" {
		t.Fatalf("explain of a refusal = %v %v, want a reason", got, err)
	}
	if _, err := u.call(asAna, "sys:auth:explain", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "permission": "doc.read"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a user without scorix.roles.grant explained: %v", err)
	}
}

func TestAGrantWithAnExpiryShowsItAndAPastExpiryIsRefused(t *testing.T) {
	u := docApp(t, app.Authz{})
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if _, err := u.call(root, "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer", "expiresAt": until.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	list, err := u.call(root, "sys:auth:bindings:list", map[string]any{"subjectKind": "user", "subjectId": ana.ID})
	bs, _ := list["bindings"].([]any)
	if err != nil || len(bs) != 1 || bs[0].(map[string]any)["expiresAt"] != until.Format(time.RFC3339) {
		t.Fatalf("bindings = %v %v, want viewer until %v", list, err, until)
	}
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer",
		"resourceType": "doc", "resourceId": "1", "expiresAt": "2020-01-01T00:00:00Z"}); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a grant that already expired = %v, want invalid", err)
	}
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer",
		"resourceType": "doc", "resourceId": "2", "expiresAt": until.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	grants, err := u.call(root, "sys:auth:grants:list", map[string]any{"subjectKind": "user", "subjectId": ana.ID})
	gs, _ := grants["grants"].([]any)
	if err != nil || len(gs) != 1 || gs[0].(map[string]any)["expiresAt"] != until.Format(time.RFC3339) {
		t.Fatalf("grants = %v %v, want doc 2 until %v", grants, err, until)
	}
}

func TestTheDailySweepDropsIdleThrottlesAndExpiredGrants(t *testing.T) {
	u := docApp(t, app.Authz{})
	ctx := context.Background()
	ana, _ := u.person(t, "ana")
	now := time.Now()
	if err := u.web().dir.Fail(ctx, identity.AccountKey("ghost"), now.Add(-2*identity.ThrottleRetention)); err != nil {
		t.Fatal(err)
	}
	if err := u.web().stores.Bindings.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: ana.ID, Role: "viewer", Expires: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	u.sweepExpiredOnce(ctx, now)
	if th, err := u.web().dir.Throttle(ctx, identity.AccountKey("ghost")); err != nil || th.Fails != 0 {
		t.Fatalf("an idle throttle key = %+v %v, want it swept", th, err)
	}
	if u.web().expiring == nil {
		t.Fatal("the app keeps no grant sweeper")
	}
	if n, err := u.web().expiring.SweepExpired(ctx, now); err != nil || n != 0 {
		t.Fatalf("a second sweep found %d %v, want the daily sweep to have taken it", n, err)
	}
}

func TestExplainGivesItsReasonAsACodeAUICanTranslate(t *testing.T) {
	u := docApp(t, app.Authz{})
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	if _, err := u.call(root, "sys:auth:grants:grant", map[string]any{"subjectKind": "user", "subjectId": ana.ID, "role": "viewer", "resourceType": "doc", "resourceId": "1"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		subject, permission, resource string
		code                          string
		params                        map[string]any
	}{
		{ana.ID, "doc.read", "1", local.ReasonRoleOn, map[string]any{"role": "viewer", "resource": "doc:1"}},
		{ana.ID, "doc.write", "1", local.ReasonNoGrant, map[string]any{"permission": "doc.write"}},
		{ana.ID, "doc.write", "", local.ReasonNoGlobalRole, map[string]any{"permission": "doc.write"}},
		{ana.ID, "doc.nothing", "", local.ReasonNoRole, map[string]any{"permission": "doc.nothing"}},
	}
	for _, c := range cases {
		req := map[string]any{"subjectKind": "user", "subjectId": c.subject, "permission": c.permission}
		if c.resource != "" {
			req["resourceType"], req["resourceId"] = "doc", c.resource
		}
		got, err := u.call(root, "sys:auth:explain", req)
		if err != nil || got["reasonCode"] != c.code || !reflect.DeepEqual(got["reasonParams"], c.params) || got["reason"] == "" {
			t.Errorf("%s on %q = %v %v, want %s %v beside the text", c.permission, c.resource, got, err, c.code, c.params)
		}
	}
	rootID := u.session(t, func() *http.Client { b := u.browser(t); u.signIn(t, b, "root", strongPassword); return b }()).Principal.ID
	if got, err := u.call(root, "sys:auth:explain", map[string]any{"subjectKind": "user", "subjectId": rootID, "permission": "doc.read"}); err != nil || got["reasonCode"] != authz.ReasonSuperuser {
		t.Errorf("the superuser = %v %v", got, err)
	}
}
