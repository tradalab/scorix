package authz

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

type fakeEngine struct {
	mu      sync.Mutex
	allow   map[string]bool
	err     error
	block   bool
	checks  []Request
	batches int
}

func key(r Request) string {
	return r.Subject.ID + " " + r.Action + " " + r.Resource.Type + ":" + r.Resource.ID
}

func (f *fakeEngine) Check(ctx context.Context, r Request) (Decision, error) {
	f.mu.Lock()
	f.checks = append(f.checks, r)
	block, err := f.block, f.err
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return Decision{}, ctx.Err()
	}
	if err != nil {
		return Decision{}, err
	}
	if f.allow[key(r)] {
		return Decision{Allow: true, Reason: "granted"}, nil
	}
	return Decision{Reason: "no grant"}, nil
}

func (f *fakeEngine) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.checks)
}

type batchEngine struct{ *fakeEngine }

func (b batchEngine) CheckMany(ctx context.Context, rs []Request) ([]Decision, error) {
	b.mu.Lock()
	b.batches++
	b.mu.Unlock()
	out := make([]Decision, len(rs))
	for i, r := range rs {
		out[i] = Decision{Allow: b.allow[key(r)]}
	}
	return out, nil
}

var (
	ana = kernel.Principal{Kind: kernel.User, ID: "ana"}
	cy  = kernel.Principal{Kind: kernel.User, ID: "cy"}
)

func rolesOf(m map[string][]string) SubjectFunc {
	return func(_ context.Context, p kernel.Principal) (map[string]any, error) {
		return map[string]any{"roles": m[p.ID]}, nil
	}
}

func TestTheDecisionTable(t *testing.T) {
	type row struct {
		mode      Mode
		superuser bool
		engine    string
		wantAllow bool
		reason    string
		audited   string
	}
	rows := []row{
		{Enforcing, false, "allow", true, "granted", ""},
		{Enforcing, false, "deny", false, "no grant", ""},
		{Enforcing, false, "error", false, ReasonEngineError, ""},
		{Enforcing, false, "timeout", false, ReasonEngineError, ""},
		{Enforcing, true, "deny", true, ReasonSuperuser, "superuser"},
		{Enforcing, true, "error", true, ReasonSuperuser, "superuser"},
		{Permissive, false, "allow", true, "granted", ""},
		{Permissive, false, "deny", true, ReasonPermissive, "permissive_deny"},
		{Permissive, false, "error", true, ReasonPermissive, "permissive_deny"},
		{Permissive, true, "deny", true, ReasonSuperuser, "superuser"},
		{Disabled, false, "deny", true, ReasonDisabled, ""},
		{Disabled, false, "error", true, ReasonDisabled, ""},
	}
	for _, r := range rows {
		name := fmt.Sprintf("%s/superuser=%v/%s", r.mode, r.superuser, r.engine)
		t.Run(name, func(t *testing.T) {
			e := &fakeEngine{allow: map[string]bool{}}
			switch r.engine {
			case "allow":
				e.allow["ana conn.read connection:a"] = true
			case "error":
				e.err = errors.New("engine down")
			case "timeout":
				e.block = true
			}
			held := map[string][]string{}
			if r.superuser {
				held["ana"] = []string{"viewer", "root"}
			}
			var audits []string
			a := New(e, Options{Mode: r.mode, Superuser: "root", Timeout: 20 * time.Millisecond, Subject: rolesOf(held),
				Auditor: func(_ context.Context, au kernel.Audit) { audits = append(audits, au.Decision+" "+au.Principal.ID) }})
			call := kernel.Enter(context.Background(), "/s/Read", ana)
			req, err := a.Request(call, ana, "conn.read", Entity{Type: "connection", ID: "a"})
			if err != nil {
				t.Fatal(err)
			}
			d, err := a.Check(call, req)
			if err != nil || d.Allow != r.wantAllow || d.Reason != r.reason {
				t.Fatalf("decision = %+v %v, want allow %v reason %q", d, err, r.wantAllow, r.reason)
			}
			var want []string
			if r.audited != "" {
				want = []string{r.audited + " ana"}
			}
			if !reflect.DeepEqual(audits, want) {
				t.Fatalf("audits = %v, want %v", audits, want)
			}
			err = a.AllowOn(context.Background(), ana, "conn.read", kernel.Resource{Type: "connection", ID: "a"})
			if (err == nil) != r.wantAllow {
				t.Fatalf("AllowOn = %v, want allow %v", err, r.wantAllow)
			}
			if !r.wantAllow {
				var told any
				if r.reason == ReasonEngineError {
					told = ReasonEngineError
				}
				var fe *fault.Error
				if !errors.As(err, &fe) || fe.Code != fault.CodeDenied || fe.Details["reason"] != told || fe.Details["permission"] != "conn.read" {
					t.Fatalf("refusal = %#v", err)
				}
			}
		})
	}
}

func TestTheSubjectCarriesItsKindPropertiesAndTheCallContext(t *testing.T) {
	a := New(&fakeEngine{}, Options{Subject: func(context.Context, kernel.Principal) (map[string]any, error) {
		return map[string]any{"roles": []string{"viewer"}, "teams": []string{"ops"}, "kind": "forged"}, nil
	}})
	at := time.Unix(1_700_000_000, 0)
	ctx := kernel.WithVia(context.Background(), kernel.ViaREST)
	ctx = kernel.WithAuthInfo(ctx, kernel.AuthInfo{Acr: "mfa", Amr: []string{"pwd", "otp"}, AuthTime: at})
	ctx = kernel.WithAct(ctx, []kernel.Principal{{Kind: kernel.User, ID: "bo"}})
	ctx = kernel.Enter(ctx, "/acme.v1.Links/Get", ana)
	req, err := a.Request(ctx, ana, "conn.read", Entity{})
	if err != nil {
		t.Fatal(err)
	}
	want := Request{
		Subject: Entity{Type: "user", ID: "ana", Properties: map[string]any{"roles": []string{"viewer"}, "teams": []string{"ops"}, "kind": "user"}},
		Action:  "conn.read",
		Context: map[string]any{"via": "rest", "acr": "mfa", "amr": []string{"pwd", "otp"}, "auth_time": at.Unix(), "act": []string{"user:bo"}, "procedure": "/acme.v1.Links/Get"},
	}
	if !reflect.DeepEqual(req, want) {
		t.Fatalf("request = %+v\nwant      %+v", req, want)
	}
}

func TestASubjectThatCannotBeReadIsDenied(t *testing.T) {
	broken := func(context.Context, kernel.Principal) (map[string]any, error) { return nil, errors.New("db down") }
	a := New(&fakeEngine{}, Options{Subject: broken})
	if err := a.Allow(context.Background(), ana, "conn.read"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("err = %v, want denied", err)
	}
	if _, err := a.PlanFor(context.Background(), ana, "conn.read", "connection"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("plan err = %v, want denied", err)
	}
	if err := New(&fakeEngine{}, Options{Subject: broken, Mode: Disabled}).Allow(context.Background(), ana, "conn.read"); err != nil {
		t.Fatalf("disabled mode refused: %v", err)
	}
}

func TestADecisionIsCachedForTheSameRequestUntilItsTTL(t *testing.T) {
	e := &fakeEngine{allow: map[string]bool{"ana conn.read connection:a": true}}
	a := New(e, Options{})
	now := time.Unix(1_000, 0)
	a.now = func() time.Time { return now }
	ctx := context.Background()
	check := func(p kernel.Principal, id string) bool {
		return a.AllowOn(ctx, p, "conn.read", kernel.Resource{Type: "connection", ID: id}) == nil
	}
	for range 2 {
		if !check(ana, "a") || check(cy, "a") {
			t.Fatal("wrong decisions")
		}
	}
	if e.calls() != 2 {
		t.Fatalf("engine asked %d times, want once per distinct request", e.calls())
	}
	if check(ana, "b"); e.calls() != 3 {
		t.Fatalf("another resource reused a decision: %d calls", e.calls())
	}
	now = now.Add(31 * time.Second)
	if check(ana, "a"); e.calls() != 4 {
		t.Fatalf("an expired decision was reused: %d calls", e.calls())
	}
	a.Forget()
	if check(ana, "a"); e.calls() != 5 {
		t.Fatalf("Forget kept a decision: %d calls", e.calls())
	}
}

func TestAnEngineErrorIsNeverCached(t *testing.T) {
	e := &fakeEngine{err: errors.New("down")}
	a := New(e, Options{})
	_ = a.Allow(context.Background(), ana, "conn.read")
	e.mu.Lock()
	e.err = nil
	e.allow = map[string]bool{"ana conn.read :": true}
	e.mu.Unlock()
	if err := a.Allow(context.Background(), ana, "conn.read"); err != nil {
		t.Fatalf("a failed decision stuck: %v", err)
	}
}

func TestANegativeCacheTTLAsksTheEngineEveryTime(t *testing.T) {
	e := &fakeEngine{}
	a := New(e, Options{CacheTTL: -1})
	for range 3 {
		_ = a.Allow(context.Background(), ana, "conn.read")
	}
	if e.calls() != 3 {
		t.Fatalf("engine asked %d times, want 3", e.calls())
	}
}

func TestCheckManyLoopsCheckWithoutABatcherAndBatchesWithOne(t *testing.T) {
	reqs := []Request{
		{Subject: Entity{Type: "user", ID: "ana"}, Action: "conn.read", Resource: Entity{Type: "connection", ID: "a"}},
		{Subject: Entity{Type: "user", ID: "ana"}, Action: "conn.read", Resource: Entity{Type: "connection", ID: "b"}},
		{Subject: Entity{Type: "user", ID: "ana"}, Action: "conn.read", Resource: Entity{Type: "connection", ID: "c"}},
	}
	allow := map[string]bool{"ana conn.read connection:a": true, "ana conn.read connection:c": true}
	plain := &fakeEngine{allow: allow}
	ds, err := New(plain, Options{}).CheckMany(context.Background(), reqs)
	if err != nil || ds[0].Allow != true || ds[1].Allow != false || ds[2].Allow != true || plain.calls() != 3 {
		t.Fatalf("loop = %+v %v after %d checks", ds, err, plain.calls())
	}
	batched := batchEngine{&fakeEngine{allow: allow}}
	ds, err = New(batched, Options{}).CheckMany(context.Background(), reqs)
	if err != nil || ds[0].Allow != true || ds[1].Allow != false || ds[2].Allow != true || batched.batches != 1 || batched.calls() != 0 {
		t.Fatalf("batch = %+v %v after %d batches %d checks", ds, err, batched.batches, batched.calls())
	}
}

type shortBatch struct{ *fakeEngine }

func (shortBatch) CheckMany(context.Context, []Request) ([]Decision, error) {
	return []Decision{{Allow: true}}, nil
}

func TestABatchThatAnswersTheWrongCountDeniesAll(t *testing.T) {
	reqs := []Request{{Action: "a"}, {Action: "b"}}
	ds, _ := New(shortBatch{&fakeEngine{}}, Options{}).CheckMany(context.Background(), reqs)
	if len(ds) != len(reqs) {
		t.Fatalf("%d decisions for %d requests", len(ds), len(reqs))
	}
	for _, d := range ds {
		if d.Allow || d.Reason != ReasonEngineError {
			t.Fatalf("decisions = %+v", ds)
		}
	}
}

type planner struct {
	*fakeEngine
	f kernel.Filter
}

func (p planner) Plan(context.Context, Entity, string, string) (kernel.Filter, error) {
	return p.f, nil
}

type lister struct {
	*fakeEngine
	ids   []string
	pages int
}

func (l *lister) List(_ context.Context, _ Entity, _, _ string, page Page) ([]string, Page, error) {
	l.pages++
	start := 0
	if page.Token != "" {
		_, _ = fmt.Sscan(page.Token, &start)
	}
	end := min(start+min(page.Limit, 100), len(l.ids))
	next := Page{}
	if end < len(l.ids) {
		next.Token = fmt.Sprint(end)
	}
	return l.ids[start:end], next, nil
}

func ids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("c%04d", i)
	}
	return out
}

func TestAPlanUsesThePlannerThenTheListerThenAPostCheck(t *testing.T) {
	ctx := context.Background()
	cond := kernel.Filter{Kind: kernel.FilterCond, Cond: &kernel.Cond{Op: kernel.CondEq, Attr: "owner", Value: "ana"}}
	for name, c := range map[string]struct {
		e    Engine
		want kernel.Filter
	}{
		"planner":           {planner{&fakeEngine{}, cond}, cond},
		"lister":            {&lister{fakeEngine: &fakeEngine{}, ids: []string{"b", "a"}}, kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"a", "b"}}},
		"lister paged":      {&lister{fakeEngine: &fakeEngine{}, ids: ids(250)}, kernel.Filter{Kind: kernel.FilterIDs, IDs: ids(250)}},
		"lister at the cap": {&lister{fakeEngine: &fakeEngine{}, ids: ids(1000)}, kernel.Filter{Kind: kernel.FilterIDs, IDs: ids(1000)}},
		"lister over cap":   {&lister{fakeEngine: &fakeEngine{}, ids: ids(1001)}, kernel.Filter{Kind: kernel.FilterCheck}},
		"lister empty":      {&lister{fakeEngine: &fakeEngine{}}, kernel.Filter{Kind: kernel.FilterNever}},
		"check only":        {&fakeEngine{}, kernel.Filter{Kind: kernel.FilterCheck}},
	} {
		got, err := New(c.e, Options{}).PlanFor(ctx, ana, "conn.read", "connection")
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: plan = %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

type failingPlanner struct{ *fakeEngine }

func (failingPlanner) Plan(context.Context, Entity, string, string) (kernel.Filter, error) {
	return kernel.Filter{}, errors.New("engine down")
}

func TestAPlanUnderTheModesAndTheSuperuser(t *testing.T) {
	ctx := context.Background()
	only := kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"a"}}
	always := kernel.Filter{Kind: kernel.FilterAlways}
	held := rolesOf(map[string][]string{"ana": {"root"}})
	for name, c := range map[string]struct {
		e       Engine
		o       Options
		want    kernel.Filter
		refused bool
	}{
		"enforcing":            {planner{&fakeEngine{}, only}, Options{}, only, false},
		"enforcing error":      {failingPlanner{&fakeEngine{}}, Options{}, kernel.Filter{}, true},
		"permissive narrowed":  {planner{&fakeEngine{}, only}, Options{Mode: Permissive}, always, false},
		"permissive error":     {failingPlanner{&fakeEngine{}}, Options{Mode: Permissive}, always, false},
		"disabled":             {failingPlanner{&fakeEngine{}}, Options{Mode: Disabled}, always, false},
		"superuser":            {failingPlanner{&fakeEngine{}}, Options{Superuser: "root", Subject: held}, always, false},
		"superuser not named":  {planner{&fakeEngine{}, only}, Options{Subject: held}, only, false},
		"lister error is deny": {&errLister{&fakeEngine{}}, Options{}, kernel.Filter{}, true},
	} {
		got, err := New(c.e, c.o).PlanFor(ctx, ana, "conn.read", "connection")
		if c.refused {
			if fault.CodeOf(err) != fault.CodeDenied || !strings.Contains(fmt.Sprint(err.(*fault.Error).Details), ReasonEngineError) {
				t.Errorf("%s: err = %v, want denied engine_error", name, err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: plan = %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

type errLister struct{ *fakeEngine }

func (errLister) List(context.Context, Entity, string, string, Page) ([]string, Page, error) {
	return nil, Page{}, errors.New("down")
}

func TestAdmitRequestThroughAnAuthorizerHidesARefusedResource(t *testing.T) {
	e := &fakeEngine{allow: map[string]bool{"ana conn.read connection:a": true}}
	a := New(e, Options{})
	rule := kernel.Rule{Permission: "conn.read", Resource: kernel.ResourceRef{Type: "connection", Field: "id"}, HideDenied: true}
	at := func(id string) context.Context {
		return kernel.WithRequest(context.Background(), kernel.JSONFields([]byte(`{"id":"`+id+`"}`)))
	}
	if _, err := rule.AdmitRequest(at("a"), ana, a); err != nil {
		t.Fatalf("granted resource refused: %v", err)
	}
	if _, err := rule.AdmitRequest(at("b"), ana, a); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("err = %v, want not_found", err)
	}
}

func TestValidateRefusesUndeclaredAccess(t *testing.T) {
	rules := map[string]kernel.Rule{
		"/s/Open":   {Anonymous: true},
		"/s/Bare":   {},
		"/s/Read":   {Permission: "conn.read"},
		"/s/Orphan": {Permission: "conn.purge"},
	}
	roles := []Role{{Name: "viewer", Permissions: []string{"conn.read"}}}
	err := New(&fakeEngine{}, Options{RequireDeclared: true, Roles: roles}).Validate(rules, nil)
	if err == nil || !strings.Contains(err.Error(), "/s/Bare names no permission") || !strings.Contains(err.Error(), "/s/Orphan needs conn.purge, which no declared role grants") ||
		strings.Contains(err.Error(), "/s/Open") || strings.Contains(err.Error(), "/s/Read") {
		t.Fatalf("err = %v", err)
	}
	if err := New(&fakeEngine{}, Options{RequireDeclared: true, Roles: roles, Superuser: "root"}).Validate(map[string]kernel.Rule{"/s/Orphan": {Permission: "conn.purge"}}, nil); err != nil {
		t.Fatalf("a superuser covers every permission: %v", err)
	}
	if err := New(&fakeEngine{}, Options{}).Validate(rules, nil); err != nil {
		t.Fatalf("without RequireDeclared or roles nothing is refused: %v", err)
	}
}

func TestParseModeTakesTheThreeModesAndEmptyIsEnforcing(t *testing.T) {
	for in, want := range map[string]Mode{"": Enforcing, "enforcing": Enforcing, "permissive": Permissive, " disabled ": Disabled} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q %v", in, got, err)
		}
	}
	if _, err := ParseMode("off"); err == nil {
		t.Error("ParseMode took off")
	}
}

type enumerating struct {
	planner
	held []string
}

func (e enumerating) Permissions(context.Context, Entity) ([]string, error) { return e.held, nil }

func refuseRole(role string) func(context.Context, Decision) error {
	return func(_ context.Context, d Decision) error {
		if d.Context["superuser"] == role || d.Context["role"] == role {
			return fault.New(fault.CodeStepUp, "role "+role+" needs mfa")
		}
		return nil
	}
}

type roleEngine struct{ *fakeEngine }

func (r roleEngine) Check(ctx context.Context, req Request) (Decision, error) {
	d, err := r.fakeEngine.Check(ctx, req)
	if d.Allow {
		d.Context = map[string]any{"role": "admin"}
	}
	return d, err
}

func TestAListingRunsTheAllowedHookForTheSuperuserAndOnTheGlobalDecisionBehindANarrowedPlan(t *testing.T) {
	ctx := context.Background()
	only := kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"a"}}
	root := Options{Superuser: "root", Subject: rolesOf(map[string][]string{"ana": {"root"}}), Allowed: refuseRole("root")}
	if _, err := New(planner{&fakeEngine{}, only}, root).PlanFor(ctx, ana, "conn.read", "connection"); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("superuser without mfa: %v", err)
	}
	global := roleEngine{&fakeEngine{allow: map[string]bool{"ana conn.read :": true}}}
	if _, err := New(planner{global.fakeEngine, only}, Options{Allowed: refuseRole("admin")}).PlanFor(ctx, ana, "conn.read", "connection"); err != nil {
		t.Fatalf("the hook saw no role, so it lets the listing through: %v", err)
	}
	e := struct {
		roleEngine
		Planner
	}{global, planner{global.fakeEngine, only}}
	if _, err := New(e, Options{Allowed: refuseRole("admin")}).PlanFor(ctx, ana, "conn.read", "connection"); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("a global admin without mfa: %v", err)
	}
	got, err := New(planner{&fakeEngine{}, only}, Options{Allowed: refuseRole("admin")}).PlanFor(ctx, ana, "conn.read", "connection")
	if err != nil || got.Kind != kernel.FilterCheck {
		t.Fatalf("with no global decision for the hook each row is checked: %+v %v", got, err)
	}
	if got, err := New(planner{&fakeEngine{}, only}, Options{}).PlanFor(ctx, ana, "conn.read", "connection"); err != nil || !reflect.DeepEqual(got, only) {
		t.Fatalf("without a hook the plan stands: %+v %v", got, err)
	}
}

func TestPermissionsLeavesOutWhatTheAllowedHookWouldRefuse(t *testing.T) {
	ctx := context.Background()
	root := Options{Superuser: "root", Subject: rolesOf(map[string][]string{"ana": {"root"}}), Allowed: refuseRole("root")}
	if held, known := New(&fakeEngine{}, root).Permissions(ctx, ana, []string{"a", "b"}); !known || len(held) != 0 {
		t.Fatalf("superuser without mfa holds %v, known %v", held, known)
	}
	allow := map[string]bool{"ana a :": true, "ana b :": true}
	e := struct {
		roleEngine
		Enumerator
	}{roleEngine{&fakeEngine{allow: allow}}, enumerating{held: []string{"a", "b"}}}
	if held, known := New(e, Options{Allowed: refuseRole("admin")}).Permissions(ctx, ana, []string{"a", "b"}); !known || len(held) != 0 {
		t.Fatalf("admin without mfa holds %v, known %v", held, known)
	}
	if held, _ := New(e, Options{}).Permissions(ctx, ana, []string{"a", "b"}); len(held) != 2 {
		t.Fatalf("without a hook every enumerated permission is held: %v", held)
	}
}

func TestTheSuperuserIsAuditedOncePerCallWithItsProcedureAndNotOutsideACall(t *testing.T) {
	var audits []kernel.Audit
	a := New(&fakeEngine{}, Options{Superuser: "root", Subject: rolesOf(map[string][]string{"ana": {"root"}}),
		Auditor: func(_ context.Context, au kernel.Audit) { audits = append(audits, au) }})
	call := kernel.Enter(context.Background(), "/acme.Users/Create", ana)
	if err := a.Allow(call, ana, "users.create"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AllowMany(call, ana, "roles.grant", []kernel.Resource{{Type: "role", ID: "x"}, {Type: "role", ID: "y"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PlanFor(call, ana, "users.read", "user"); err != nil {
		t.Fatal(err)
	}
	if err := a.Allow(context.Background(), ana, "users.read"); err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].Procedure != "/acme.Users/Create" || audits[0].Decision != ReasonSuperuser {
		t.Fatalf("audits = %+v", audits)
	}
}

type excluding struct {
	*fakeEngine
	without map[string]bool
}

func (e excluding) CheckWithout(_ context.Context, r Request, _ string) (Decision, error) {
	return Decision{Allow: e.without[r.Action]}, nil
}

func TestPermissionsOfABlockedSuperuserAreWhatTheirOtherRolesStillAllow(t *testing.T) {
	ctx := context.Background()
	opts := Options{Superuser: "root", Subject: rolesOf(map[string][]string{"ana": {"root"}}), Allowed: func(_ context.Context, d Decision) error {
		if d.Reason == ReasonSuperuser {
			return fault.New(fault.CodeStepUp, "mfa")
		}
		return nil
	}}
	a := New(excluding{&fakeEngine{}, map[string]bool{"b": true}}, opts)
	declared := []string{"c", "b", "a"}
	held, known := a.Permissions(ctx, ana, declared)
	var allowed []string
	for _, perm := range []string{"a", "b", "c"} {
		if a.Allow(ctx, ana, perm) == nil {
			allowed = append(allowed, perm)
		}
	}
	if !known || !reflect.DeepEqual(held, allowed) || !reflect.DeepEqual(held, []string{"b"}) {
		t.Fatalf("Permissions %v, known %v; Allow passes %v", held, known, allowed)
	}
}

type answer struct{ check func() Decision }

func (e answer) Check(context.Context, Request) (Decision, error) { return e.check(), nil }

func refusalOf(t *testing.T, a *Authorizer) map[string]any {
	t.Helper()
	err := a.AllowOn(context.Background(), ana, "conn.read", kernel.Resource{Type: "connection", ID: "a"})
	var fe *fault.Error
	if !errors.As(err, &fe) || fe.Code != fault.CodeDenied {
		t.Fatalf("AllowOn = %v, want denied", err)
	}
	return fe.Details
}

func TestARefusalTellsTheCallerOnlyWhatTheEngineWroteForUsers(t *testing.T) {
	got := refusalOf(t, New(answer{func() Decision {
		return Decision{Reason: "ADMIN ONLY risk 93", Params: map[string]string{"reason_user": "Ask your lead"}}
	}}, Options{}))
	if want := (map[string]any{"permission": "conn.read", "reason_user": "Ask your lead"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("details = %v, want %v", got, want)
	}
}

func TestAnEngineThatPanicsDeniesTheCallInsteadOfEndingTheProcess(t *testing.T) {
	got := refusalOf(t, New(answer{func() Decision { panic("boom") }}, Options{}))
	if got["reason"] != ReasonEngineError {
		t.Fatalf("details = %v, want %s", got, ReasonEngineError)
	}
}

func TestMadeUpPermissionsCannotGrowTheMetricWithoutEnd(t *testing.T) {
	a := New(&fakeEngine{}, Options{})
	for i := range maxPermissionLabels {
		a.label(fmt.Sprint("p", i))
	}
	if first, late := a.label("p0"), a.label("made.up"); first != "p0" || late != "other" {
		t.Fatalf("labels = %q %q, want p0 and other", first, late)
	}
}
