package authzen

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/kernel"
)

type pdp struct {
	m      authztest.Model
	search bool
	batch  bool
	answer func(w http.ResponseWriter, r *http.Request) bool

	mu        sync.Mutex
	semantics []string
	auth      []string
}

func (p *pdp) seen() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.semantics), slices.Clone(p.auth)
}

func (p *pdp) decide(r Request) map[string]any {
	ok := p.m.Allows(authz.Request{Subject: r.Subject, Action: r.Action.Name, Resource: r.Resource})
	return map[string]any{"decision": ok}
}

func (p *pdp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.auth = append(p.auth, r.Header.Get("Authorization"))
	p.mu.Unlock()
	if p.answer != nil && p.answer(w, r) {
		return
	}
	base := "http://" + r.Host
	switch r.URL.Path {
	case "/.well-known/authzen-configuration":
		md := map[string]any{"policy_decision_point": base, "access_evaluation_endpoint": base + "/access/v1/evaluation"}
		if p.batch {
			md["access_evaluations_endpoint"] = base + "/access/v1/evaluations"
		}
		if p.search {
			md["search_resource_endpoint"] = base + "/access/v1/search/resource"
		}
		_ = json.NewEncoder(w).Encode(md)
	case "/access/v1/evaluation":
		var req Request
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Action.Name == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(p.decide(req))
	case "/access/v1/evaluations":
		if !p.batch {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Subject     *Entity        `json:"subject"`
			Action      *Action        `json:"action"`
			Resource    *Entity        `json:"resource"`
			Evaluations []Request      `json:"evaluations"`
			Options     map[string]any `json:"options"`
			Context     map[string]any `json:"context"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s, _ := req.Options["evaluations_semantic"].(string)
		p.mu.Lock()
		p.semantics = append(p.semantics, s)
		p.mu.Unlock()
		out := make([]map[string]any, 0, len(req.Evaluations))
		for _, e := range req.Evaluations {
			if e.Subject.Type == "" && req.Subject != nil {
				e.Subject = *req.Subject
			}
			if e.Action.Name == "" && req.Action != nil {
				e.Action = *req.Action
			}
			if e.Resource.Type == "" && req.Resource != nil {
				e.Resource = *req.Resource
			}
			out = append(out, p.decide(e))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"evaluations": out})
	case "/access/v1/search/resource":
		if !p.search {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Subject  Entity         `json:"subject"`
			Action   Action         `json:"action"`
			Resource map[string]any `json:"resource"`
			Page     struct {
				Token string `json:"token"`
				Limit int    `json:"limit"`
			} `json:"page"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if _, ok := req.Resource["id"]; ok {
			http.Error(w, "a search names no resource id", http.StatusBadRequest)
			return
		}
		typ, _ := req.Resource["type"].(string)
		ids := p.m.Visible(req.Subject, req.Action.Name, typ)
		from, _ := strconv.Atoi(req.Page.Token)
		to := len(ids)
		if req.Page.Limit > 0 && from+req.Page.Limit < to {
			to = from + req.Page.Limit
		}
		next := ""
		if to < len(ids) {
			next = strconv.Itoa(to)
		}
		results := []Entity{}
		for _, id := range ids[min(from, len(ids)):to] {
			results = append(results, Entity{Type: typ, ID: id})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"page": map[string]any{"next_token": next}, "results": results})
	default:
		http.NotFound(w, r)
	}
}

func serve(t *testing.T, p *pdp) *httptest.Server {
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv
}

func TestTheEngineHoldsTheSharedModel(t *testing.T) {
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine {
		e, err := NewSearch(Options{URL: serve(t, &pdp{m: m, search: true, batch: true}).URL})
		if err != nil {
			t.Fatal(err)
		}
		return e
	})
}

func TestDiscoveryUsesTheAdvertisedEndpointsAndListsOnlyWithSearch(t *testing.T) {
	ctx := context.Background()
	p := &pdp{m: authztest.Shared, search: true, batch: true}
	e, err := Discover(ctx, Options{URL: serve(t, p).URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.(authz.Lister); !ok {
		t.Fatalf("a PDP with search_resource_endpoint gave %T, not a Lister", e)
	}
	plain, err := Discover(ctx, Options{URL: serve(t, &pdp{m: authztest.Shared}).URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.(authz.Lister); ok {
		t.Fatal("a PDP without search became a Lister")
	}
	ds, err := plain.(authz.Batcher).CheckMany(ctx, []authz.Request{
		{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: "a"}},
		{Subject: authz.Entity{Type: "user", ID: "cy"}, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: "a"}},
	})
	if err != nil || len(ds) != 2 || !ds[0].Allow || ds[1].Allow {
		t.Fatalf("CheckMany without an evaluations endpoint = %+v %v", ds, err)
	}
}

func TestDiscoveryRefusesMetadataForAnotherDecisionPoint(t *testing.T) {
	p := &pdp{answer: func(w http.ResponseWriter, r *http.Request) bool {
		_ = json.NewEncoder(w).Encode(map[string]any{"policy_decision_point": "https://evil.example", "access_evaluation_endpoint": "https://evil.example/access/v1/evaluation"})
		return true
	}}
	if _, err := Discover(context.Background(), Options{URL: serve(t, p).URL}); err == nil {
		t.Fatal("metadata naming another PDP was used")
	}
}

func TestBatchesAskForEveryEvaluation(t *testing.T) {
	p := &pdp{m: authztest.Shared, batch: true}
	e, _ := New(Options{URL: serve(t, p).URL})
	if _, err := e.CheckMany(context.Background(), []authz.Request{{Action: "x"}, {Action: "y"}}); err != nil {
		t.Fatal(err)
	}
	if semantics, _ := p.seen(); len(semantics) != 1 || semantics[0] != "execute_all" {
		t.Fatalf("semantics sent %v, want execute_all", semantics)
	}
}

func TestTheTokenIsSentAsABearer(t *testing.T) {
	p := &pdp{m: authztest.Shared}
	e, _ := New(Options{URL: serve(t, p).URL, Token: "s3cret"})
	_, _ = e.Check(context.Background(), authz.Request{Action: "x"})
	if _, auth := p.seen(); len(auth) != 1 || auth[0] != "Bearer s3cret" {
		t.Fatalf("Authorization %v", auth)
	}
}

func TestAnythingShortOfAClearDecisionIsAnError(t *testing.T) {
	answers := map[string]func(w http.ResponseWriter){
		"a 500":                   func(w http.ResponseWriter) { w.WriteHeader(500); _, _ = w.Write([]byte(`{"decision":true}`)) },
		"a 401":                   func(w http.ResponseWriter) { w.WriteHeader(401) },
		"no decision":             func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"context":{}}`)) },
		"a string decision":       func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"decision":"true"}`)) },
		"not JSON":                func(w http.ResponseWriter) { _, _ = w.Write([]byte(`yes`)) },
		"a short evaluations":     func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"evaluations":[{"decision":true}]}`)) },
		"an evaluation sans data": func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"evaluations":[{"decision":true},{}]}`)) },
		"search without results":  func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"page":{"next_token":""}}`)) },
		"search of another type":  func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"results":[{"type":"group","id":"g"}]}`)) },
	}
	two := []authz.Request{{Action: "a"}, {Action: "b"}}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			p := &pdp{batch: true, search: true, answer: func(w http.ResponseWriter, r *http.Request) bool { answer(w); return true }}
			e, _ := NewSearch(Options{URL: serve(t, p).URL})
			ctx := context.Background()
			switch {
			case strings.HasPrefix(name, "search"):
				if _, _, err := e.List(ctx, authz.Entity{Type: "user", ID: "ana"}, "connection.read", "connection", authz.Page{}); err == nil {
					t.Fatal("List succeeded")
				}
			case strings.Contains(name, "evaluation"):
				if ds, err := e.CheckMany(ctx, two); err == nil {
					t.Fatalf("CheckMany = %+v", ds)
				}
			default:
				if d, err := e.Check(ctx, two[0]); err == nil {
					t.Fatalf("Check = %+v", d)
				}
			}
		})
	}
}

func TestATimeoutOrACancelledContextIsAnError(t *testing.T) {
	block := make(chan struct{})
	p := &pdp{answer: func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-block:
		case <-r.Context().Done():
		}
		return true
	}}
	srv := serve(t, p)
	defer close(block)
	e, _ := New(Options{URL: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if d, err := e.Check(ctx, authz.Request{Action: "x"}); err == nil {
		t.Fatalf("Check under an expired context = %+v", d)
	}
	slow, _ := New(Options{URL: srv.URL, HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}})
	if d, err := slow.Check(context.Background(), authz.Request{Action: "x"}); err == nil {
		t.Fatalf("Check past the client timeout = %+v", d)
	}
}

func TestNewRefusesAURLThatIsNotHTTP(t *testing.T) {
	for _, u := range []string{"", "pdp.example", "ftp://pdp.example", "http://"} {
		if _, err := New(Options{URL: u}); err == nil {
			t.Errorf("New(%q) succeeded", u)
		}
	}
}

func TestTheDecisionPointsContextComesBackWithTheDecision(t *testing.T) {
	p := &pdp{m: authztest.Shared, answer: func(w http.ResponseWriter, r *http.Request) bool {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"decision":false,"context":{"reason":"r1","reason_admin":{"403":"Request failed policy C076E82F"}}}`))
		return true
	}}
	e, err := New(Options{URL: serve(t, p).URL})
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "connection.read"})
	want := map[string]any{"reason": "r1", "reason_admin": map[string]any{"403": "Request failed policy C076E82F"}}
	if err != nil || d.Allow || d.Reason != "Request failed policy C076E82F" || !reflect.DeepEqual(d.Context, want) {
		t.Fatalf("Check = %+v %v, want the reason_admin text and context %v", d, err, want)
	}
}

func TestReasonsAreReadFromTheAuthZENReasonObjects(t *testing.T) {
	for _, c := range []struct {
		context         string
		reason, forUser string
	}{
		{`{"reason_admin":{"403":"Request failed policy C076E82F"},"reason_user":{"403":"Insufficient privileges. Contact your administrator"}}`,
			"Request failed policy C076E82F", "Insufficient privileges. Contact your administrator"},
		{`{"reason_user":{"en":"Ask your team lead"}}`, "Ask your team lead", "Ask your team lead"},
		{`{"reason":"plain text from an older PDP"}`, "plain text from an older PDP", ""},
		{`{"reason_admin":"not an object"}`, "", ""},
	} {
		p := &pdp{m: authztest.Shared, answer: func(w http.ResponseWriter, r *http.Request) bool {
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"decision":false,"context":` + c.context + `}`))
			return true
		}}
		e, err := New(Options{URL: serve(t, p).URL})
		if err != nil {
			t.Fatal(err)
		}
		d, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "connection.read"})
		if err != nil || d.Reason != c.reason || d.Params["reason_user"] != c.forUser {
			t.Errorf("context %s gave reason %q, params %v, %v; want %q and %q", c.context, d.Reason, d.Params, err, c.reason, c.forUser)
		}
	}
}

func TestASearchSendsTheCallContextAsCheckDoes(t *testing.T) {
	var sent struct {
		Context map[string]any `json:"context"`
	}
	p := &pdp{answer: func(w http.ResponseWriter, r *http.Request) bool {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = w.Write([]byte(`{"results":[]}`))
		return true
	}}
	e, _ := NewSearch(Options{URL: serve(t, p).URL})
	ctx := kernel.WithAuthInfo(kernel.WithVia(context.Background(), kernel.ViaMCP), kernel.AuthInfo{Acr: "mfa"})
	if _, _, err := e.List(ctx, authz.Entity{Type: "user", ID: "ana"}, "a", "t", authz.Page{}); err != nil {
		t.Fatal(err)
	}
	if sent.Context["via"] != "mcp" || sent.Context["acr"] != "mfa" {
		t.Fatalf("context sent %v", sent.Context)
	}
}
