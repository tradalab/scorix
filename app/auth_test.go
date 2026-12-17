package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	pb "github.com/tradalab/scorix/idl/scorixpb"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

type seen struct {
	who kernel.Principal
	via kernel.Via
}

func ruledApp(t *testing.T, opt Options) (*App, *seen) {
	t.Helper()
	opt.URL = "scorix://app/index.html"
	a, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	s := &seen{}
	a.Command("keys:flush", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		s.who, _ = kernel.PrincipalFrom(ctx)
		s.via = kernel.ViaFrom(ctx)
		return "flushed", nil
	})
	a.Rule("keys:flush", kernel.Rule{Effect: kernel.EffectDestructive, Permission: "keys.admin", Audit: true})
	a.Command("keys:get", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "v", nil })
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly})
	return a, s
}

func TestAWebSocketCallRunsAsItsCallerThroughItsRule(t *testing.T) {
	var audits []kernel.Audit
	a, s := ruledApp(t, Options{Audit: func(_ context.Context, r kernel.Audit) { audits = append(audits, r) }})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	c := dialWS(t, ts)
	t.Cleanup(func() { _ = c.Close() })
	for _, name := range []string{"keys:get", "keys:flush"} {
		wsSend(t, c, webview.Message{ID: name, Kind: "command", Name: name, State: "start"})
		if m := wsRecv(t, c); m.State != "done" {
			t.Fatalf("%s: %+v", name, m)
		}
	}
	if s.who != LocalPrincipal() || s.via != kernel.ViaWebSocket {
		t.Errorf("the handler saw %+v over %q", s.who, s.via)
	}
	if len(audits) != 1 || audits[0].Procedure != "keys:flush" || audits[0].Transport != "ws" || audits[0].Principal != LocalPrincipal() {
		t.Errorf("audits = %+v, want only the write", audits)
	}
}

func TestThePolicyRefusesAPermissionOverIPC(t *testing.T) {
	a, s := ruledApp(t, Options{Policy: kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return errors.New("not an admin") })})
	ctx := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	if _, err := a.reg.Invoke(ctx, "keys:flush", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("err = %v", err)
	}
	if s.who.ID != "" {
		t.Error("a refused call reached its handler")
	}
}

func TestTheGateRefusesACallWithNoPrincipal(t *testing.T) {
	a, s := ruledApp(t, Options{})
	for _, ctx := range []context.Context{context.Background(), kernel.WithVia(context.Background(), kernel.ViaWebSocket), kernel.WithVia(context.Background(), kernel.ViaIPC)} {
		if _, err := a.reg.Invoke(ctx, "keys:flush", nil); fault.CodeOf(err) != fault.CodeUnauthenticated {
			t.Fatalf("via %q: err = %v", kernel.ViaFrom(ctx), err)
		}
	}
	if s.who.ID != "" || s.via != "" {
		t.Fatal("a call with no principal reached its handler")
	}
}

func TestAnInProcessCallWithNoPrincipalSkipsTheGate(t *testing.T) {
	a, _ := ruledApp(t, Options{Policy: kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return errors.New("no") })})
	if _, err := a.reg.Invoke(kernel.WithVia(context.Background(), kernel.ViaInternal), "keys:flush", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reg.Invoke(inProcess(context.Background()), "keys:flush", nil); err != nil {
		t.Fatal(err)
	}
}

func TestAnMCPAgentNeedsTheUsersYesForADestructiveTool(t *testing.T) {
	a, s := ruledApp(t, Options{})
	if _, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", false), "keys:flush", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("a command not offered as a tool: %v", err)
	}
	a.MCPTool(MCPTool{Name: "keys_flush", Command: "keys:flush", Destructive: true})
	if _, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", false), "keys:flush", nil); fault.CodeOf(err) != fault.CodeConfirm {
		t.Fatalf("unconfirmed: %v", err)
	}
	if _, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", true), "keys:flush", nil); err != nil {
		t.Fatal(err)
	}
	if s.who.Kind != kernel.Agent || !strings.HasPrefix(s.who.ID, "mcp:claude") || s.via != kernel.ViaMCP {
		t.Errorf("the handler saw %+v over %q", s.who, s.via)
	}
}

func TestAContractThatDeniesAgentsOutranksTheMCPTool(t *testing.T) {
	a, _ := ruledApp(t, Options{})
	a.MCPTool(MCPTool{Name: "keys_get", Command: "keys:get"})
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly, Agent: kernel.AgentDeny})
	if _, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", true), "keys:get", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("err = %v", err)
	}
}

func TestMeNamesTheCallerAndTheDoorItCameIn(t *testing.T) {
	a, _ := ruledApp(t, Options{})
	raw, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", false), "sys:auth:me", nil)
	if err != nil {
		t.Fatal(err)
	}
	me := &pb.AuthMe{}
	_ = protojson.Unmarshal(raw, me)
	if me.Kind != string(kernel.Agent) || me.Id != "mcp:claude" || me.Via != string(kernel.ViaMCP) || len(me.Act) != 2 || me.Act[0] != "user:"+LocalPrincipal().ID {
		t.Fatalf("me = %+v", me)
	}
}

func TestWebModeRefusesTheNetworkWithNoSignInUnlessToldTo(t *testing.T) {
	t.Setenv("SCORIX_WEB_INSECURE", "")
	newApp := func(o Options) *App {
		a, err := New(o)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	open := newApp(Options{})
	for _, addr := range []string{"127.0.0.1:8080", "localhost:1", "[::1]:9"} {
		if err := open.refuseOpenWeb(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{"0.0.0.0:8080", ":8080", "10.0.0.5:80"} {
		if err := open.refuseOpenWeb(addr); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_INSECURE=1") || !strings.Contains(err.Error(), "SCORIX_WEB_PEERS") {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, a := range []*App{newApp(Options{WebToken: "s"}), newApp(Options{WebInsecure: true})} {
		if err := a.refuseOpenWeb("0.0.0.0:8080"); err != nil {
			t.Errorf("%+v: %v", a.opts, err)
		}
	}
	t.Setenv("SCORIX_WEB_INSECURE", "1")
	if err := open.refuseOpenWeb("0.0.0.0:8080"); err != nil {
		t.Errorf("env: %v", err)
	}
}

func TestTheInAppAssistantCallsAsAnAgentTheUserConfirmed(t *testing.T) {
	a, s := ruledApp(t, Options{})
	tool := MCPTool{Name: "keys_flush", Command: "keys:flush", Destructive: true, InputSchema: json.RawMessage(`{"type":"object"}`)}
	a.MCPTool(tool)
	if _, err := a.agentRun(tool)(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if s.who != (kernel.Principal{Kind: kernel.Agent, ID: "mcp:assistant"}) {
		t.Fatalf("the command saw %+v", s.who)
	}
}

type docPolicy struct{ allowed map[string]bool }

func (p docPolicy) Allow(context.Context, kernel.Principal, string) error { return nil }

func (p docPolicy) AllowOn(_ context.Context, _ kernel.Principal, perm string, r kernel.Resource) error {
	if p.allowed[r.ID] {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "no %s on %s", perm, r.ID)
}

func (p docPolicy) PlanFor(context.Context, kernel.Principal, string, string) (kernel.Filter, error) {
	return kernel.Filter{Kind: kernel.FilterCheck}, nil
}

func (p docPolicy) AllowMany(_ context.Context, _ kernel.Principal, _ string, rs []kernel.Resource) ([]bool, error) {
	out := make([]bool, len(rs))
	for i, r := range rs {
		out[i] = p.allowed[r.ID]
	}
	return out, nil
}

type doc struct {
	ID string `json:"id"`
}

type docs struct {
	Docs []doc `json:"docs"`
}

type denyEngine struct{}

func (denyEngine) Check(context.Context, authz.Request) (authz.Decision, error) {
	return authz.Decision{}, nil
}

func TestTheDesktopGateChecksTheRequestedResource(t *testing.T) {
	a := desktop(t, docPolicy{allowed: map[string]bool{"a": true}})
	a.Command("doc:get", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return doc{ID: "x"}, nil })
	a.Rule("doc:get", kernel.Rule{Permission: "doc.read", Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
	ctx := caller(context.Background(), kernel.ViaIPC, kernel.Principal{Kind: kernel.User, ID: "ana"})
	if _, err := a.reg.Invoke(ctx, "doc:get", json.RawMessage(`{"id":"a"}`)); err != nil {
		t.Fatalf("an allowed resource: %v", err)
	}
	if _, err := a.reg.Invoke(ctx, "doc:get", json.RawMessage(`{"id":"b"}`)); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("another resource went through: %v", err)
	}
	if _, err := a.reg.Invoke(ctx, "doc:get", json.RawMessage(`{}`)); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("a request naming no resource: %v", err)
	}
}

func TestAListOverIPCIsFilteredAfterTheRead(t *testing.T) {
	a := desktop(t, docPolicy{allowed: map[string]bool{"a": true, "c": true}})
	all := func() *docs { return &docs{Docs: []doc{{"a"}, {"b"}, {"c"}, {"d"}}} }
	rule := kernel.Rule{Permission: "doc.read", ResourceList: "doc", Effect: kernel.EffectReadonly}
	a.Command("doc:list", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return all(), nil })
	a.Rule("doc:list", rule)
	RegisterServerStream(a, "doc:watch", func(_ context.Context, _ *struct{}, out Sink[docs]) error { return out.Send(all()) })
	a.Rule("doc:watch", rule)
	ctx := caller(context.Background(), kernel.ViaIPC, kernel.Principal{Kind: kernel.User, ID: "ana"})
	raw, err := a.reg.Invoke(ctx, "doc:list", nil)
	if err != nil || string(raw) != `{"docs":[{"id":"a"},{"id":"c"}]}` {
		t.Fatalf("command: %s %v", raw, err)
	}
	var frames []string
	ok, err := a.reg.InvokeStream(ctx, "doc:watch", nil, func(v any) error {
		b, _ := json.Marshal(v)
		frames = append(frames, string(b))
		return nil
	})
	if !ok || err != nil || len(frames) != 1 || frames[0] != `{"docs":[{"id":"a"},{"id":"c"}]}` {
		t.Fatalf("stream: %v %v %v", ok, err, frames)
	}
	a.Command("doc:raw", func(context.Context, json.RawMessage, ipc.Stream) (any, error) {
		return json.RawMessage(`{"docs":[]}`), nil
	})
	a.Rule("doc:raw", rule)
	if _, err := a.reg.Invoke(ctx, "doc:raw", nil); fault.CodeOf(err) != fault.CodeInternal {
		t.Fatalf("a listing that cannot be checked was not refused: %v", err)
	}
}

func TestAnRpcWithoutAPermissionStopsStartup(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html", Authz: Authz{Engine: denyEngine{}}})
	if err != nil {
		t.Fatal(err)
	}
	a.Rule("app:open", kernel.Rule{Effect: kernel.EffectReadonly})
	a.Rule("app:read", kernel.Rule{Permission: "scorix.audit.read"})
	err = a.RunWeb("127.0.0.1:0")
	if err == nil || !strings.Contains(err.Error(), "app:open") || strings.Contains(err.Error(), "app:read") {
		t.Fatalf("startup went on: %v", err)
	}
}

func TestCanRefusesMoreThanAHundredChecks(t *testing.T) {
	a, _ := ruledApp(t, Options{})
	checks := make([]map[string]string, maxCanChecks+1)
	for i := range checks {
		checks[i] = map[string]string{"permission": "keys.admin"}
	}
	ask := func(n int) (json.RawMessage, error) {
		body, _ := json.Marshal(map[string]any{"checks": checks[:n]})
		return a.reg.Invoke(remote("bo"), "sys:auth:can", body)
	}
	if _, err := ask(maxCanChecks + 1); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("101 checks: %v", err)
	}
	raw, err := ask(maxCanChecks)
	if err != nil || strings.Count(string(raw), "true") != maxCanChecks {
		t.Fatalf("100 checks: %s %v", raw, err)
	}
}

func TestAnEventPermissionNoRoleHoldsStopsStartup(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html", Authz: Authz{Engine: denyEngine{}, Roles: []authz.Role{{Name: "viewer", Permissions: []string{"doc.read"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	a.EventRule("doc:changed", kernel.Rule{Permission: "doc.read"})
	a.EventRule("doc:purged", kernel.Rule{Permission: "doc.purge"})
	a.EventRule("sys:auth:somethingElse", kernel.Rule{Permission: "scorix.nobody"})
	err = a.startAuthz(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "doc:purged") || strings.Contains(err.Error(), "doc:changed") || strings.Contains(err.Error(), "sys:auth") {
		t.Fatalf("startup: %v", err)
	}
}

type allowEngine struct{}

func (allowEngine) Check(context.Context, authz.Request) (authz.Decision, error) {
	return authz.Decision{Allow: true}, nil
}

func TestACommandWithNoRuleIsRefusedToARemoteCallerOnceAuthzDecides(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html", Authz: Authz{Engine: allowEngine{}, Roles: []authz.Role{{Name: "viewer", Permissions: []string{"doc.read"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	ok := func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return "ok", nil }
	a.Command("doc:read", ok)
	a.Rule("doc:read", kernel.Rule{Permission: "doc.read"})
	a.Command("doc:bare", ok)
	if err := a.startAuthz(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reg.Invoke(remote("bo"), "doc:read", nil); err != nil {
		t.Fatalf("a ruled command: %v", err)
	}
	if _, err := a.reg.Invoke(remote("bo"), "doc:bare", nil); fault.CodeOf(err) != fault.CodeDenied || !strings.Contains(err.Error(), "doc:bare has no rule") {
		t.Fatalf("a command with no rule: %v", err)
	}
	if _, err := a.reg.Invoke(caller(context.Background(), kernel.ViaIPC, LocalPrincipal()), "doc:bare", nil); err != nil {
		t.Fatalf("the person at this device: %v", err)
	}
}

func TestEachChunkOfAListingCommandIsFilteredAfterTheRead(t *testing.T) {
	a := desktop(t, docPolicy{allowed: map[string]bool{"a": true, "c": true}})
	var chunk *docs
	var chunkErr, rawErr error
	a.Command("doc:progress", func(_ context.Context, _ json.RawMessage, s ipc.Stream) (any, error) {
		chunk = &docs{Docs: []doc{{"a"}, {"b"}, {"c"}, {"d"}}}
		chunkErr = s.Chunk(chunk)
		rawErr = s.Chunk(json.RawMessage(`{"docs":[]}`))
		return &docs{}, nil
	})
	a.Rule("doc:progress", kernel.Rule{Permission: "doc.read", ResourceList: "doc", Effect: kernel.EffectReadonly})
	if _, err := a.reg.Invoke(caller(context.Background(), kernel.ViaIPC, kernel.Principal{Kind: kernel.User, ID: "ana"}), "doc:progress", nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(chunk); chunkErr != nil || string(b) != `{"docs":[{"id":"a"},{"id":"c"}]}` {
		t.Fatalf("chunk: %s %v", b, chunkErr)
	}
	if fault.CodeOf(rawErr) != fault.CodeInternal {
		t.Fatalf("a chunk that cannot be checked was sent: %v", rawErr)
	}
}

func TestANestedCallInheritsNothingOfTheOuterListingOrRequest(t *testing.T) {
	a := desktop(t, docPolicy{allowed: map[string]bool{"a": true}})
	type inner struct {
		filter, request bool
	}
	var got inner
	a.Command("doc:raw", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		_, got.filter = kernel.FilterFrom(ctx)
		_, got.request = kernel.RequestFrom(ctx)
		return &struct{ N int }{7}, nil
	})
	a.Rule("doc:raw", kernel.Rule{})
	a.Command("doc:one", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return nil, nil })
	a.Rule("doc:one", kernel.Rule{Permission: "doc.read", Resource: kernel.ResourceRef{Type: "doc", Field: "id"}})
	var raw json.RawMessage
	var rawErr, oneErr error
	a.Command("doc:list", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		raw, rawErr = a.reg.Invoke(ctx, "doc:raw", nil)
		_, oneErr = a.reg.Invoke(ctx, "doc:one", nil)
		return &docs{Docs: []doc{{"a"}, {"b"}}}, nil
	})
	a.Rule("doc:list", kernel.Rule{Permission: "doc.read", ResourceList: "doc"})
	out, err := a.reg.Invoke(remote("ana"), "doc:list", json.RawMessage(`{"id":"a"}`))
	if err != nil || string(out) != `{"docs":[{"id":"a"}]}` {
		t.Fatalf("the listing itself = %s, %v", out, err)
	}
	if rawErr != nil || string(raw) != `{"N":7}` {
		t.Errorf("the outer post-filter ran on the nested reply: %s, %v", raw, rawErr)
	}
	if got.filter || got.request {
		t.Errorf("the nested call saw the outer filter %v, request %v", got.filter, got.request)
	}
	if fault.CodeOf(oneErr) != fault.CodeInvalid {
		t.Errorf("a nested call with no request was checked on the outer call's id: %v", oneErr)
	}
}

func TestANestedCallWithNoRequestAuditsNoneOfTheOuterOne(t *testing.T) {
	var body json.RawMessage
	a := desktop(t, nil)
	a.opts.Audit = func(_ context.Context, rec kernel.Audit) { body = rec.Body }
	a.Command("in", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		a.authzAudit(ctx, kernel.Audit{Procedure: "in"})
		return nil, nil
	})
	a.Command("out", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		_, err := a.reg.Invoke(ctx, "in", nil)
		return nil, err
	})
	if _, err := a.reg.Invoke(remote("ana"), "out", json.RawMessage(`{"id":"outer"}`)); err != nil || body != nil {
		t.Fatalf("the nested audit body is %s, %v", body, err)
	}
}

func TestAnAgentActsForTheUserWhoRanIt(t *testing.T) {
	a, _ := mcpApp(t, false)
	ana := kernel.Principal{Kind: kernel.User, ID: "ana"}
	assistant := kernel.Principal{Kind: kernel.Agent, ID: "mcp:assistant"}
	var act []kernel.Principal
	var who kernel.Principal
	var atDevice bool
	var abilities []string
	a.Command("whoami", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		act, atDevice = kernel.ActFrom(ctx), kernel.AtDevice(ctx)
		who, _ = kernel.PrincipalFrom(ctx)
		abilities, _ = kernel.AbilitiesFrom(ctx)
		return nil, nil
	})
	a.Rule("whoami", kernel.Rule{Effect: kernel.EffectReadonly})
	a.MCPTool(MCPTool{Name: "whoami", Command: "whoami", InputSchema: json.RawMessage(`{"type":"object"}`)})
	tool := agentTool(t, a, "whoami")
	for name, c := range map[string]struct {
		ctx  context.Context
		want []kernel.Principal
	}{
		"web user":         {kernel.WithAbilities(remote("ana"), []string{"x"}), []kernel.Principal{ana, assistant}},
		"window":           {caller(context.Background(), kernel.ViaIPC, LocalPrincipal()), []kernel.Principal{LocalPrincipal(), assistant}},
		"nobody named":     {context.Background(), []kernel.Principal{LocalPrincipal(), assistant}},
		"agent for a user": {kernel.WithAct(caller(context.Background(), kernel.ViaMCP, assistant), []kernel.Principal{ana, assistant}), []kernel.Principal{ana, assistant, assistant}},
	} {
		if _, err := tool.Run(c.ctx, json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(act, c.want) {
			t.Errorf("%s: act = %v, want %v", name, act, c.want)
		}
		if who != assistant || atDevice {
			t.Errorf("%s: the agent called as %v, at the device %v", name, who, atDevice)
		}
		if name == "web user" && !slices.Equal(abilities, []string{"x"}) {
			t.Errorf("the agent lost the limit of the user's credential: %v", abilities)
		}
	}
}

func TestTheSinkContextIsTheAdmittedOne(t *testing.T) {
	a := desktop(t, docPolicy{allowed: map[string]bool{"a": true}})
	var filter kernel.Filter
	var planned bool
	var can error
	RegisterServerStream(a, "doc:watch", func(_ context.Context, _ *doc, out Sink[docs]) error {
		filter, planned = kernel.FilterFrom(out.Context())
		can = kernel.Can(out.Context(), "doc.read", kernel.Resource{Type: "doc", ID: "a"})
		return nil
	})
	a.Rule("doc:watch", kernel.Rule{Permission: "doc.read", ResourceList: "doc", FilterInHandler: true})
	done := make(chan struct{}, 1)
	d := ipc.NewDispatcher(a.reg, func([]byte) error { done <- struct{}{}; return nil })
	d.BindContext(remote("ana"))
	raw, _ := json.Marshal(webview.Message{ID: "1", Kind: webview.KindRPC, Name: "doc:watch", State: webview.StateOpen, Data: json.RawMessage(`{}`)})
	d.Handle(raw)
	<-done
	if !planned || filter.Kind != kernel.FilterCheck || can != nil {
		t.Fatalf("Sink.Context(): filter %+v %v, Can %v", filter, planned, can)
	}
}
