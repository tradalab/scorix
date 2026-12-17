package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
)

type resourcePol struct {
	allowed map[string]bool
	asked   []string
	filter  Filter
	planErr error
}

func (r *resourcePol) Allow(_ context.Context, _ Principal, permission string) error {
	r.asked = append(r.asked, "allow "+permission)
	if r.allowed[permission] {
		return nil
	}
	return errors.New("not held")
}

func (r *resourcePol) AllowOn(_ context.Context, _ Principal, permission string, res Resource) error {
	key := permission + " " + res.Type + ":" + res.ID
	r.asked = append(r.asked, "on "+key)
	if r.allowed[key] {
		return nil
	}
	return errors.New("not held on it")
}

func (r *resourcePol) PlanFor(_ context.Context, _ Principal, permission, typ string) (Filter, error) {
	r.asked = append(r.asked, "plan "+permission+" "+typ)
	return r.filter, r.planErr
}

var ana = Principal{Kind: User, ID: "ana"}

func withID(id string) context.Context {
	return WithRequest(context.Background(), JSONFields(json.RawMessage(`{"id":"`+id+`"}`)))
}

func TestAdmitRequestChecksThePermissionOnTheNamedResource(t *testing.T) {
	pol := &resourcePol{allowed: map[string]bool{"conn.read connection:a": true}}
	rule := Rule{Permission: "conn.read", Resource: ResourceRef{Type: "connection", Field: "id"}}
	if _, err := rule.AdmitRequest(withID("a"), ana, pol); err != nil {
		t.Fatalf("a granted resource refused: %v", err)
	}
	_, err := rule.AdmitRequest(withID("b"), ana, pol)
	if fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("err = %v, want denied", err)
	}
	if want := []string{"on conn.read connection:a", "on conn.read connection:b"}; !reflect.DeepEqual(pol.asked, want) {
		t.Fatalf("asked %v, want %v", pol.asked, want)
	}
}

func TestAdmitRequestWithoutTheResourceFieldIsInvalid(t *testing.T) {
	pol := &resourcePol{allowed: map[string]bool{}}
	rule := Rule{Permission: "conn.read", Resource: ResourceRef{Type: "connection", Field: "id"}}
	for name, ctx := range map[string]context.Context{
		"no request":    context.Background(),
		"missing field": WithRequest(context.Background(), JSONFields(json.RawMessage(`{"other":"x"}`))),
		"empty id":      withID(""),
	} {
		if _, err := rule.AdmitRequest(ctx, ana, pol); fault.CodeOf(err) != fault.CodeInvalid {
			t.Errorf("%s: err = %v, want invalid", name, err)
		}
	}
	if len(pol.asked) != 0 {
		t.Fatalf("the policy was asked %v without a resource", pol.asked)
	}
}

func TestHideDeniedAnswersARefusalAsNotFound(t *testing.T) {
	pol := &resourcePol{allowed: map[string]bool{}}
	rule := Rule{Permission: "conn.read", Resource: ResourceRef{Type: "connection", Field: "id"}, HideDenied: true}
	if _, err := rule.AdmitRequest(withID("b"), ana, pol); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("err = %v, want not_found", err)
	}
	down := &faultPol{err: fault.New(fault.CodeUnavailable, "down")}
	if _, err := rule.AdmitRequest(withID("b"), ana, down); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("err = %v, want the policy's own unavailable kept", err)
	}
}

type faultPol struct{ err error }

func (f *faultPol) Allow(context.Context, Principal, string) error { return f.err }
func (f *faultPol) AllowOn(context.Context, Principal, string, Resource) error {
	return f.err
}

func TestAPlainPolicyIsAskedForTheResourcePermissionAsBefore(t *testing.T) {
	var asked []string
	pol := PolicyFunc(func(_ context.Context, _ Principal, perm string) error {
		asked = append(asked, perm)
		return nil
	})
	rule := Rule{Permission: "conn.read", Resource: ResourceRef{Type: "connection", Field: "id"}, ResourceList: "connection"}
	ctx, err := rule.AdmitRequest(context.Background(), ana, pol)
	if err != nil || !reflect.DeepEqual(asked, []string{"conn.read"}) {
		t.Fatalf("err = %v asked %v", err, asked)
	}
	if _, ok := FilterFrom(ctx); ok {
		t.Fatal("a policy that cannot plan put a filter in the context")
	}
}

func TestAListingPutsThePlannersFilterInTheContext(t *testing.T) {
	want := Filter{Kind: FilterIDs, IDs: []string{"a", "b"}}
	pol := &resourcePol{filter: want}
	ctx, err := (Rule{Permission: "conn.read", ResourceList: "connection"}).AdmitRequest(context.Background(), ana, pol)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := FilterFrom(ctx)
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("filter = %+v %v, want %+v", got, ok, want)
	}
	if !reflect.DeepEqual(pol.asked, []string{"plan conn.read connection"}) {
		t.Fatalf("asked %v", pol.asked)
	}
	pol.planErr = errors.New("engine down")
	if _, err := (Rule{Permission: "conn.read", ResourceList: "connection"}).AdmitRequest(context.Background(), ana, pol); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a failed plan let the call through: %v", err)
	}
}

func TestMaxAgeAsksAnOldOrUnknownSignInToStepUp(t *testing.T) {
	rule := Rule{MaxAge: 15 * time.Minute, Acr: "mfa"}
	fresh := WithAuthInfo(context.Background(), AuthInfo{Acr: "mfa", AuthTime: time.Now().Add(-time.Minute)})
	if _, err := rule.AdmitRequest(fresh, ana, nil); err != nil {
		t.Fatalf("a fresh sign-in refused: %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"old":     WithAuthInfo(context.Background(), AuthInfo{Acr: "mfa", AuthTime: time.Now().Add(-time.Hour)}),
		"unknown": WithAuthInfo(context.Background(), AuthInfo{Acr: "mfa"}),
	} {
		_, err := rule.AdmitRequest(ctx, ana, nil)
		var fe *fault.Error
		if !errors.As(err, &fe) || fe.Code != fault.CodeStepUp || fe.Details["max_age"] != int64(900) || fe.Details["acr"] != "mfa" {
			t.Errorf("%s: err = %#v, want step_up with max_age 900 and acr mfa", name, err)
		}
	}
}

func TestAdmitRequestKeepsAdmitsCallerChecksFirst(t *testing.T) {
	pol := &resourcePol{allowed: map[string]bool{}}
	rule := Rule{Permission: "conn.read", Resource: ResourceRef{Type: "connection", Field: "id"}, Acr: "mfa", MaxAge: time.Minute}
	if _, err := rule.AdmitRequest(withID("a"), ana, pol); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("err = %v, want step_up", err)
	}
	agent := Principal{Kind: Agent, ID: "bot"}
	if _, err := (Rule{Effect: EffectDestructive}).AdmitRequest(context.Background(), agent, pol); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("err = %v, want the agent rule to refuse", err)
	}
	if len(pol.asked) != 0 {
		t.Fatalf("the policy was asked %v before the caller checks passed", pol.asked)
	}
}

func TestAdmittingACallDropsTheFilterOfTheCallAroundIt(t *testing.T) {
	outer := WithFilter(context.Background(), Filter{Kind: FilterCheck})
	ctx, err := Rule{}.AdmitRequest(outer, Principal{Kind: User, ID: "ana"}, PolicyFunc(func(context.Context, Principal, string) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := FilterFrom(ctx); ok {
		t.Fatalf("the nested call still carries %+v", f)
	}
}
