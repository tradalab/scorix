package opa

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/authz/sqlfilter"
	"github.com/tradalab/scorix/kernel"
)

const (
	decisionPath = "scorix/authz/allow"
	filterPath   = "scorix/authz/include"
)

func fake(t *testing.T, m authztest.Model) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input authz.Request `json:"input"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, `{"code":"invalid_parameter"}`, http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/data/" + decisionPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": m.Allows(body.Input)})
		case "/v1/compile/" + filterPath:
			if r.Header.Get("Accept") != UCAST {
				http.Error(w, `{"code":"invalid_parameter"}`, http.StatusBadRequest)
				return
			}
			ids := m.Visible(body.Input.Subject, body.Input.Action, body.Input.Resource.Type)
			if ids == nil {
				ids = []string{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
				"query": map[string]any{"type": "field", "field": "row.id", "operator": "in", "value": ids},
			}})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTheEngineHoldsTheSharedModel(t *testing.T) {
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine {
		e, err := New(Options{URL: fake(t, m).URL, Decision: decisionPath, Filter: filterPath})
		if err != nil {
			t.Fatal(err)
		}
		return e
	})
}

func answering(t *testing.T, status int, body string) *Engine {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	e, err := New(Options{URL: srv.URL, Decision: decisionPath, Filter: filterPath})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestADecisionThatIsNotAClearBooleanIsAnError(t *testing.T) {
	for name, a := range map[string]struct {
		status int
		body   string
	}{
		"undefined":            {200, `{}`},
		"a string":             {200, `{"result":"true"}`},
		"an object sans allow": {200, `{"result":{"deny":false}}`},
		"a 500":                {500, `{"result":true}`},
		"a 400":                {400, `{"code":"invalid_parameter"}`},
		"not JSON":             {200, `true`},
	} {
		if d, err := answering(t, a.status, a.body).Check(context.Background(), authz.Request{Action: "x"}); err == nil {
			t.Errorf("%s: Check = %+v", name, d)
		}
	}
}

func TestAnObjectDecisionCarriesItsReason(t *testing.T) {
	d, err := answering(t, 200, `{"result":{"allow":false,"reason":"suspended"}}`).Check(context.Background(), authz.Request{Action: "x"})
	if err != nil || d.Allow || d.Reason != "suspended" {
		t.Fatalf("Check = %+v %v", d, err)
	}
}

func TestCompiledQueriesBecomeFilters(t *testing.T) {
	eq := func(attr string, v any) kernel.Cond { return kernel.Cond{Op: kernel.CondEq, Attr: attr, Value: v} }
	cases := map[string]struct {
		body string
		want kernel.Filter
	}{
		"no result is never":          {`{}`, kernel.Filter{Kind: kernel.FilterNever}},
		"a result without query":      {`{"result":{}}`, kernel.Filter{Kind: kernel.FilterNever}},
		"an empty query is always":    {`{"result":{"query":{}}}`, kernel.Filter{Kind: kernel.FilterAlways}},
		"lt has no cond form":         {`{"result":{"query":{"type":"field","field":"t.price","operator":"lte","value":500}}}`, kernel.Filter{Kind: kernel.FilterCheck}},
		"startswith has no cond form": {`{"result":{"query":{"type":"field","field":"t.name","operator":"startswith","value":"a"}}}`, kernel.Filter{Kind: kernel.FilterCheck}},
		"field to field is a check":   {`{"result":{"query":{"type":"field","field":"t.a","operator":"eq","value":{"field":"t.b"}}}}`, kernel.Filter{Kind: kernel.FilterCheck}},
		"or, and, not, ne": {
			`{"result":{"query":{"operator":"or","type":"compound","value":[{"field":"resources.id","operator":"eq","type":"field","value":"a"},{"operator":"and","type":"compound","value":[{"field":"resources.owner","operator":"ne","type":"field","value":"z"},{"operator":"not","type":"compound","value":[{"field":"resources.state","operator":"eq","type":"field","value":"gone"}]}]}]}}}`,
			kernel.Filter{Kind: kernel.FilterCond, Cond: &kernel.Cond{Op: kernel.CondOr, Args: []kernel.Cond{
				eq("resources.id", "a"),
				{Op: kernel.CondAnd, Args: []kernel.Cond{
					{Op: kernel.CondNe, Attr: "resources.owner", Value: "z"},
					{Op: kernel.CondNot, Args: []kernel.Cond{eq("resources.state", "gone")}},
				}},
			}}},
		},
		"in with numbers": {
			`{"result":{"query":{"type":"field","field":"t.n","operator":"in","value":[1,2.5]}}}`,
			kernel.Filter{Kind: kernel.FilterCond, Cond: &kernel.Cond{Op: kernel.CondIn, Attr: "t.n", Values: []any{int64(1), 2.5}}},
		},
	}
	for name, c := range cases {
		f, err := answering(t, 200, c.body).Plan(context.Background(), authz.Entity{Type: "user", ID: "ana"}, "connection.read", "connection")
		if err != nil || !reflect.DeepEqual(f, c.want) {
			t.Errorf("%s: Plan = %+v %v, want %+v", name, f, err, c.want)
		}
	}
}

func TestAPlanThatCannotBeReadIsAnError(t *testing.T) {
	for name, body := range map[string]string{
		"a string query":   `{"result":{"query":"WHERE 1"}}`,
		"an empty and":     `{"result":{"query":{"type":"compound","operator":"and","value":[]}}}`,
		"in without list":  `{"result":{"query":{"type":"field","field":"t.a","operator":"in","value":"x"}}}`,
		"field sans field": `{"result":{"query":{"type":"field","operator":"eq","value":"x"}}}`,
		"not JSON":         `nope`,
	} {
		if f, err := answering(t, 200, body).Plan(context.Background(), authz.Entity{}, "a", "t"); err == nil {
			t.Errorf("%s: Plan = %+v", name, f)
		}
	}
	if f, err := answering(t, 500, `{}`).Plan(context.Background(), authz.Entity{}, "a", "t"); err == nil {
		t.Errorf("a 500: Plan = %+v", f)
	}
}

func TestWithoutAFilterRuleEachRowIsChecked(t *testing.T) {
	e, _ := New(Options{URL: "http://opa.invalid", Decision: decisionPath})
	f, err := e.Plan(context.Background(), authz.Entity{}, "a", "t")
	if err != nil || f.Kind != kernel.FilterCheck {
		t.Fatalf("Plan = %+v %v", f, err)
	}
}

func TestNewNeedsAURLAndADecisionRule(t *testing.T) {
	if _, err := New(Options{URL: "http://opa:8181"}); err == nil || !strings.Contains(err.Error(), "Decision") {
		t.Errorf("no Decision: %v", err)
	}
	if _, err := New(Options{Decision: decisionPath}); err == nil {
		t.Error("no URL was accepted")
	}
}

func TestACancelledContextIsAnError(t *testing.T) {
	e := answering(t, 200, `{"result":true}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if d, err := e.Check(ctx, authz.Request{Action: "x"}); err == nil {
		t.Fatalf("Check = %+v", d)
	}
}

func TestAnObjectResultIsTheDecisionContext(t *testing.T) {
	e := answering(t, 200, `{"result":{"allow":false,"reason":"not_owner","obligations":["log"]}}`)
	d, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "doc.read"})
	want := map[string]any{"allow": false, "reason": "not_owner", "obligations": []any{"log"}}
	if err != nil || d.Allow || d.Reason != "not_owner" || !reflect.DeepEqual(d.Context, want) {
		t.Fatalf("Check = %+v %v, want context %v", d, err, want)
	}
}

func TestAFieldKeepsItsWholePathSoTheCallersColumnsDecide(t *testing.T) {
	e := answering(t, 200, `{"result":{"query":{"type":"compound","operator":"and","value":[{"type":"field","field":"row.owner","operator":"eq","value":"ana"},{"type":"field","field":"grp.owner","operator":"eq","value":"bo"}]}}}`)
	f, err := e.Plan(context.Background(), authz.Entity{Type: "user", ID: "ana"}, "doc.read", "doc")
	if err != nil {
		t.Fatal(err)
	}
	where, args, err := sqlfilter.Where(f, map[string]string{"row.owner": "d.owner", "grp.owner": "g.owner"}, "sqlite")
	if err != nil || where != "(d.owner = ? AND g.owner = ?)" || !reflect.DeepEqual(args, []any{"ana", "bo"}) {
		t.Fatalf("Where = %q %v %v", where, args, err)
	}
}

func TestAPlanSendsTheCallContextAsCheckDoes(t *testing.T) {
	var sent struct {
		Input struct {
			Context map[string]any `json:"context"`
		} `json:"input"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = w.Write([]byte(`{"result":{"query":{}}}`))
	}))
	t.Cleanup(srv.Close)
	e, _ := New(Options{URL: srv.URL, Decision: decisionPath, Filter: filterPath})
	ctx := kernel.WithAuthInfo(kernel.WithVia(context.Background(), kernel.ViaMCP), kernel.AuthInfo{Acr: "mfa"})
	if _, err := e.Plan(ctx, authz.Entity{Type: "user", ID: "ana"}, "a", "t"); err != nil {
		t.Fatal(err)
	}
	if sent.Input.Context["via"] != "mcp" || sent.Input.Context["acr"] != "mfa" {
		t.Fatalf("context sent %v", sent.Input.Context)
	}
}
