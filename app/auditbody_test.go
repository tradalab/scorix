package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/redact"
	"github.com/tradalab/scorix/webview"
)

type signUp struct {
	Team     string `json:"team"`
	Email    string `json:"email" scorix:"pii"`
	Password string `json:"password" scorix:"secret"`
	Token    string `json:"token" scorix:"write_only"`
	Owner    struct {
		Name  string `json:"name"`
		Phone string `json:"phone" scorix:"pii"`
	} `json:"owner"`
}

func TestEveryTransportAuditsTheRedactedRequest(t *testing.T) {
	var mu sync.Mutex
	var audits []kernel.Audit
	a, err := New(Options{URL: "scorix://app/index.html", Audit: func(_ context.Context, r kernel.Audit) {
		mu.Lock()
		audits = append(audits, r)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	a.RequestType("team:join", (*signUp)(nil))
	for _, name := range []string{"team:join", "team:raw"} {
		a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "ok", nil })
		a.Rule(name, kernel.Rule{Audit: true, Agent: kernel.AgentAllow})
	}
	body := json.RawMessage(`{"team":"ops","email":"ana@example.com","password":"hunter2","token":"tok-1","extra":"x","owner":{"name":"Ana","phone":"555-0100"}}`)
	agent := kernel.Principal{Kind: kernel.Agent, ID: "bot"}
	for _, ctx := range []context.Context{
		caller(context.Background(), kernel.ViaIPC, LocalPrincipal()),
		caller(context.Background(), kernel.ViaCLI, LocalPrincipal()),
		caller(context.Background(), kernel.ViaMCP, agent),
	} {
		for _, name := range []string{"team:join", "team:raw"} {
			if _, err := a.reg.Invoke(ctx, name, body); err != nil {
				t.Fatal(err)
			}
		}
	}
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	c := dialWS(t, ts)
	t.Cleanup(func() { _ = c.Close() })
	for _, name := range []string{"team:join", "team:raw"} {
		wsSend(t, c, webview.Message{ID: name, Kind: "command", Name: name, State: "start", Data: body})
		if m := wsRecv(t, c); m.State != "done" {
			t.Fatalf("%s over ws: %+v", name, m)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(audits) != 8 {
		t.Fatalf("%d audits, want 8", len(audits))
	}
	typed := `{"owner":{"name":"Ana","phone":"` + redact.Masked + `"},"email":"` + redact.Masked + `","team":"ops"}`
	for _, rec := range audits {
		got := rec.RequestJSON()
		for _, secret := range []string{"hunter2", "tok-1"} {
			if strings.Contains(got, secret) {
				t.Errorf("%s %s recorded %s: %s", rec.Transport, rec.Procedure, secret, got)
			}
		}
		if !strings.Contains(got, `"team":"ops"`) {
			t.Errorf("%s %s recorded no request: %q", rec.Transport, rec.Procedure, got)
		}
		if rec.Procedure == "team:join" && !sameJSON(got, typed) {
			t.Errorf("%s recorded %s, want %s", rec.Transport, got, typed)
		}
	}
}

func sameJSON(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return string(xb) == string(yb)
}

func TestTheDefaultAuditLineNamesTheCallAndNeverCarriesWhatTheUserSent(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	type untagged struct {
		Password string `json:"password"`
		Note     string `json:"note"`
	}
	a.RequestType("vault:save", (*untagged)(nil))
	for _, name := range []string{"vault:save", "vault:raw"} {
		a.Command(name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "ok", nil })
		a.Rule(name, kernel.Rule{Audit: true})
		if _, err := a.reg.Invoke(caller(context.Background(), kernel.ViaIPC, LocalPrincipal()), name, json.RawMessage(`{"password":"hunter2-default","note":"diary-default"}`)); err != nil {
			t.Fatal(err)
		}
	}
	lines := strings.Join(logger.Tail(), "\n")
	for _, name := range []string{"vault:save", "vault:raw"} {
		if !strings.Contains(lines, name) {
			t.Errorf("no audit line names %s", name)
		}
	}
	for _, sent := range []string{"hunter2-default", "diary-default"} {
		if strings.Contains(lines, sent) {
			t.Errorf("the log carries %q", sent)
		}
	}
}
