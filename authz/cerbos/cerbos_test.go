package cerbos

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/kernel"
)

type pdp struct {
	m     authztest.Model
	mu    sync.Mutex
	sizes []int
	roles [][]string
}

func (p *pdp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/check/resources":
		var req struct {
			Principal principal `json:"principal"`
			Resources []entry   `json:"resources"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Principal.ID == "" || len(req.Principal.Roles) == 0 {
			http.Error(w, `{"code":3,"message":"validation error"}`, http.StatusBadRequest)
			return
		}
		if len(req.Resources) > DefaultMaxBatch {
			http.Error(w, `{"code":3,"message":"too many resources"}`, http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		p.sizes = append(p.sizes, len(req.Resources))
		p.roles = append(p.roles, req.Principal.Roles)
		p.mu.Unlock()
		subject := authz.Entity{Type: "user", ID: req.Principal.ID}
		results := make([]map[string]any, len(req.Resources))
		for i, e := range req.Resources {
			actions := map[string]string{}
			for _, a := range e.Actions {
				actions[a] = "EFFECT_DENY"
				if p.m.Allows(authz.Request{Subject: subject, Action: a, Resource: authz.Entity{Type: e.Resource.Kind, ID: e.Resource.ID}}) {
					actions[a] = "EFFECT_ALLOW"
				}
			}
			results[i] = map[string]any{"resource": map[string]string{"id": e.Resource.ID, "kind": e.Resource.Kind}, "actions": actions}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "cerbosCallId": "x"})
	case "/api/plan/resources":
		var req struct {
			Action    string    `json:"action"`
			Resource  resource  `json:"resource"`
			Principal principal `json:"principal"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Resource.Kind == "" || len(req.Principal.Roles) == 0 {
			http.Error(w, `{"code":3,"message":"validation error"}`, http.StatusBadRequest)
			return
		}
		ids := p.m.Visible(authz.Entity{Type: "user", ID: req.Principal.ID}, req.Action, req.Resource.Kind)
		filter := map[string]any{"kind": "KIND_ALWAYS_DENIED"}
		switch len(ids) {
		case 0:
		case 1:
			filter = map[string]any{"kind": "KIND_CONDITIONAL", "condition": map[string]any{"expression": map[string]any{
				"operator": "eq", "operands": []any{map[string]any{"variable": "request.resource.id"}, map[string]any{"value": ids[0]}},
			}}}
		default:
			filter = map[string]any{"kind": "KIND_CONDITIONAL", "condition": map[string]any{"expression": map[string]any{
				"operator": "in", "operands": []any{map[string]any{"variable": "request.resource.id"}, map[string]any{"value": ids}},
			}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"action": req.Action, "resourceKind": req.Resource.Kind, "filter": filter})
	default:
		http.NotFound(w, r)
	}
}

func serve(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTheEngineHoldsTheSharedModel(t *testing.T) {
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine {
		e, err := New(Options{URL: serve(t, &pdp{m: m})})
		if err != nil {
			t.Fatal(err)
		}
		return e
	})
}

func TestBatchesStayWithinTheLimitAndKeepTheirOrder(t *testing.T) {
	p := &pdp{m: authztest.Shared}
	e, _ := New(Options{URL: serve(t, p)})
	var rs []authz.Request
	var want []bool
	for i := range 130 {
		who, id := "ana", "a"
		if i%3 == 0 {
			who, id = "bo", "b"
		}
		if i%5 == 0 {
			id = "c"
		}
		rs = append(rs, authz.Request{Subject: authz.Entity{Type: "user", ID: who}, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: id}})
		want = append(want, id != "c")
	}
	ds, err := e.CheckMany(context.Background(), rs)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range ds {
		if d.Allow != want[i] {
			t.Errorf("request %d: allow %v, want %v", i, d.Allow, want[i])
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	for _, n := range p.sizes {
		if n > DefaultMaxBatch {
			t.Errorf("a call carried %d resources", n)
		}
		total += n
	}
	if total != len(rs) {
		t.Errorf("sent %d resources for %d requests", total, len(rs))
	}
}

func TestRolesComeFromTheSubjectOrElseItsType(t *testing.T) {
	p := &pdp{m: authztest.Shared}
	e, _ := New(Options{URL: serve(t, p)})
	ctx := context.Background()
	_, _ = e.Check(ctx, authz.Request{Subject: authz.Entity{Type: "user", ID: "ana", Properties: map[string]any{"roles": []any{"admin", "ops"}}}, Action: "a", Resource: authz.Entity{Type: "connection", ID: "a"}})
	_, _ = e.Check(ctx, authz.Request{Subject: authz.Entity{Type: "service", ID: "bot"}, Action: "a", Resource: authz.Entity{Type: "connection", ID: "a"}})
	p.mu.Lock()
	defer p.mu.Unlock()
	if !reflect.DeepEqual(p.roles, [][]string{{"admin", "ops"}, {"service"}}) {
		t.Fatalf("roles sent %v", p.roles)
	}
}

func TestARequestWithoutAResourceAsksAboutTheGlobalOne(t *testing.T) {
	var kind, id string
	e, _ := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Resources []entry `json:"resources"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		kind, id = req.Resources[0].Resource.Kind, req.Resources[0].Resource.ID
		_, _ = w.Write([]byte(`{"results":[{"resource":{"id":"global","kind":"global"},"actions":{"a":"EFFECT_ALLOW"}}]}`))
	}))})
	d, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "a"})
	if err != nil || !d.Allow || kind != "global" || id != "global" {
		t.Fatalf("Check = %+v %v on %s:%s", d, err, kind, id)
	}
}

func answering(t *testing.T, status int, body string) *Engine {
	e, err := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

var ana = authz.Entity{Type: "user", ID: "ana"}

func TestAnythingButAClearEffectIsAnError(t *testing.T) {
	req := authz.Request{Subject: ana, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: "a"}}
	for name, a := range map[string]struct {
		status int
		body   string
	}{
		"a 400":                {400, `{"code":3,"message":"validation error"}`},
		"a 500":                {500, `{"results":[]}`},
		"no results":           {200, `{"results":[]}`},
		"another resource":     {200, `{"results":[{"resource":{"id":"b","kind":"connection"},"actions":{"connection.read":"EFFECT_ALLOW"}}]}`},
		"no effect for action": {200, `{"results":[{"resource":{"id":"a","kind":"connection"},"actions":{}}]}`},
		"an unknown effect":    {200, `{"results":[{"resource":{"id":"a","kind":"connection"},"actions":{"connection.read":"EFFECT_NO_MATCH"}}]}`},
		"not JSON":             {200, `allow`},
	} {
		if d, err := answering(t, a.status, a.body).Check(context.Background(), req); err == nil {
			t.Errorf("%s: Check = %+v", name, d)
		}
	}
	if d, err := answering(t, 200, `{}`).Check(context.Background(), authz.Request{Action: "a"}); err == nil {
		t.Errorf("a subject without id: Check = %+v", d)
	}
}

func TestPlansBecomeFilters(t *testing.T) {
	eq := func(attr string, v any) kernel.Cond { return kernel.Cond{Op: kernel.CondEq, Attr: attr, Value: v} }
	cases := map[string]struct {
		body string
		want kernel.Filter
	}{
		"always allowed": {`{"filter":{"kind":"KIND_ALWAYS_ALLOWED"}}`, kernel.Filter{Kind: kernel.FilterAlways}},
		"always denied":  {`{"filter":{"kind":"KIND_ALWAYS_DENIED"}}`, kernel.Filter{Kind: kernel.FilterNever}},
		"eq on an attr": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"eq","operands":[{"variable":"request.resource.attr.status"},{"value":"PENDING_APPROVAL"}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCond, Cond: &kernel.Cond{Op: kernel.CondEq, Attr: "status", Value: "PENDING_APPROVAL"}},
		},
		"and of eq and ne": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"and","operands":[{"expression":{"operator":"eq","operands":[{"variable":"request.resource.attr.department"},{"value":"marketing"}]}},{"expression":{"operator":"ne","operands":[{"variable":"request.resource.attr.team"},{"value":"design"}]}}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCond, Cond: &kernel.Cond{Op: kernel.CondAnd, Args: []kernel.Cond{eq("department", "marketing"), {Op: kernel.CondNe, Attr: "team", Value: "design"}}}},
		},
		"value first, or, not, in": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"or","operands":[{"expression":{"operator":"eq","operands":[{"value":7},{"variable":"request.resource.attr.n"}]}},{"expression":{"operator":"not","operands":[{"expression":{"operator":"in","operands":[{"variable":"request.resource.id"},{"value":["a","b"]}]}}]}}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCond, Cond: &kernel.Cond{Op: kernel.CondOr, Args: []kernel.Cond{
				eq("n", int64(7)),
				{Op: kernel.CondNot, Args: []kernel.Cond{{Op: kernel.CondIn, Attr: "id", Values: []any{"a", "b"}}}},
			}}},
		},
		"gt has no cond form": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"gt","operands":[{"variable":"request.resource.attr.n"},{"value":1}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCheck},
		},
		"has has no cond form": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"has","operands":[{"variable":"request.resource.attr.owner"}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCheck},
		},
		"a nested attr is a check": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"eq","operands":[{"variable":"request.resource.attr.a.b"},{"value":1}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCheck},
		},
		"attr to attr is a check": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"eq","operands":[{"variable":"request.resource.attr.a"},{"variable":"request.resource.attr.b"}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCheck},
		},
		"an unsupported branch makes all a check": {
			`{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"and","operands":[{"expression":{"operator":"eq","operands":[{"variable":"request.resource.id"},{"value":"a"}]}},{"expression":{"operator":"lt","operands":[{"variable":"request.resource.attr.n"},{"value":1}]}}]}}}}`,
			kernel.Filter{Kind: kernel.FilterCheck},
		},
	}
	for name, c := range cases {
		f, err := answering(t, 200, c.body).Plan(context.Background(), ana, "connection.read", "connection")
		if err != nil || !reflect.DeepEqual(f, c.want) {
			t.Errorf("%s: Plan = %+v %v, want %+v", name, f, err, c.want)
		}
	}
}

func TestAPlanThatCannotBeReadIsAnError(t *testing.T) {
	for name, body := range map[string]string{
		"no filter":                  `{}`,
		"an unknown kind":            `{"filter":{"kind":"KIND_UNSPECIFIED"}}`,
		"conditional sans condition": `{"filter":{"kind":"KIND_CONDITIONAL"}}`,
		"an empty and":               `{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"and","operands":[]}}}}`,
		"eq with one operand":        `{"filter":{"kind":"KIND_CONDITIONAL","condition":{"expression":{"operator":"eq","operands":[{"value":1}]}}}}`,
		"not JSON":                   `plan`,
	} {
		if f, err := answering(t, 200, body).Plan(context.Background(), ana, "a", "t"); err == nil {
			t.Errorf("%s: Plan = %+v", name, f)
		}
	}
	if f, err := answering(t, 503, `{}`).Plan(context.Background(), ana, "a", "t"); err == nil {
		t.Errorf("a 503: Plan = %+v", f)
	}
}

func TestACancelledContextIsAnError(t *testing.T) {
	e := answering(t, 200, `{"results":[{"resource":{"id":"a","kind":"connection"},"actions":{"a":"EFFECT_ALLOW"}}]}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if d, err := e.Check(ctx, authz.Request{Subject: ana, Action: "a", Resource: authz.Entity{Type: "connection", ID: "a"}}); err == nil {
		t.Fatalf("Check = %+v", d)
	}
}

func TestAPlanSendsTheCallContextAsCheckDoes(t *testing.T) {
	var sent struct {
		Principal principal `json:"principal"`
	}
	e, _ := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = w.Write([]byte(`{"filter":{"kind":"KIND_ALWAYS_ALLOWED"}}`))
	}))})
	ctx := kernel.WithAuthInfo(kernel.WithVia(context.Background(), kernel.ViaMCP), kernel.AuthInfo{Acr: "mfa"})
	if _, err := e.Plan(ctx, ana, "a", "t"); err != nil {
		t.Fatal(err)
	}
	cc, _ := sent.Principal.Attr["context"].(map[string]any)
	if cc["via"] != "mcp" || cc["acr"] != "mfa" {
		t.Fatalf("principal attr sent %v", sent.Principal.Attr)
	}
}
