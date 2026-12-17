package authzen

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func pdp(t *testing.T, status *atomic.Int32, asked *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if s := status.Load(); s != 200 {
			w.WriteHeader(int(s))
			_, _ = w.Write([]byte(`{"decision":true}`))
			return
		}
		switch r.URL.Path {
		case "/access/v1/evaluation":
			var req Request
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]bool{"decision": req.Subject.ID == "ana" && req.Action.Name == "read" && req.Resource.ID == "/x.v1.S/Get" && req.Context["via"] == "connect"})
		case "/access/v1/evaluations":
			var req struct{ Evaluations []Request }
			_ = json.NewDecoder(r.Body).Decode(&req)
			out := make([]map[string]bool, len(req.Evaluations))
			for i, e := range req.Evaluations {
				out[i] = map[string]bool{"decision": e.Action.Name == "read"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"evaluations": out})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestThePolicyAsksOnceAndDeniesWhenTheAnswerIsNoOrMissing(t *testing.T) {
	var status, asked atomic.Int32
	status.Store(200)
	srv := pdp(t, &status, &asked)
	now := time.Unix(1_000, 0)
	p := &Policy{Endpoint: srv.URL, now: func() time.Time { return now }}
	ctx := kernel.Enter(kernel.WithVia(context.Background(), kernel.ViaConnect), "/x.v1.S/Get", kernel.Principal{Kind: kernel.User, ID: "ana"})
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	for range 3 {
		if err := p.Allow(ctx, ana, "read"); err != nil {
			t.Fatal(err)
		}
	}
	if asked.Load() != 1 {
		t.Fatalf("asked %d times within the cache window", asked.Load())
	}
	if err := p.Allow(ctx, ana, "write"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a no: %v", err)
	}
	now = now.Add(31 * time.Second)
	status.Store(503)
	if err := p.Allow(ctx, ana, "read"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a 503 after the cache expired: %v", err)
	}
	srv.Close()
	if err := p.Allow(ctx, ana, "admin"); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("an unreachable decision point: %v", err)
	}
}

func TestEvaluationsAnswersInOrder(t *testing.T) {
	var status, asked atomic.Int32
	status.Store(200)
	p := &Policy{Endpoint: pdp(t, &status, &asked).URL}
	got, err := p.Evaluations(context.Background(), []Request{{Action: Action{Name: "read"}}, {Action: Action{Name: "write"}}})
	if err != nil || len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("%v %v", got, err)
	}
}

func TestTheRequestCarriesTheAcrAndTheActorsOnlyWhenTheCallHasThem(t *testing.T) {
	who := kernel.Principal{Kind: kernel.User, ID: "u1"}
	bare := RequestOf(context.Background(), who, "read")
	if _, ok := bare.Context["acr"]; ok {
		t.Fatalf("acr without auth info: %v", bare.Context)
	}
	if _, ok := bare.Context["act"]; ok {
		t.Fatalf("act without a chain: %v", bare.Context)
	}
	ctx := kernel.WithAuthInfo(context.Background(), kernel.AuthInfo{})
	if _, ok := RequestOf(ctx, who, "read").Context["acr"]; ok {
		t.Fatal("an empty acr was sent")
	}
	ctx = kernel.WithAuthInfo(context.Background(), kernel.AuthInfo{Acr: "mfa"})
	ctx = kernel.WithAct(ctx, []kernel.Principal{who, {Kind: kernel.Agent, ID: "bot"}})
	r := RequestOf(ctx, who, "read")
	act, _ := r.Context["act"].([]string)
	if r.Context["acr"] != "mfa" || len(act) != 2 || act[1] != "agent:bot" {
		t.Fatalf("got %v", r.Context)
	}
}
