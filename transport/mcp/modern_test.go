package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"probe","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`

func modern(t *testing.T, srv *httptest.Server, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ana")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%d: not JSON: %s", res.StatusCode, raw)
	}
	return res.StatusCode, out
}

func modernHeaders(method, name string) map[string]string {
	h := map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": method}
	if name != "" {
		h["Mcp-Name"] = name
	}
	return h
}

func modernCall(name, args string) string {
	return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `,` + modernMeta + `}}`
}

func TestAModernClientDiscoversListsAndCallsWithNoHandshake(t *testing.T) {
	srv, seen := serve(t, Options{}, echo)
	code, out := modern(t, srv, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+modernMeta+`}}`, modernHeaders("server/discover", ""))
	res, _ := out["result"].(map[string]any)
	if code != 200 || res["resultType"] != "complete" || res["cacheScope"] != "private" || res["ttlMs"] != 300000.0 {
		t.Fatalf("discover = %d %v", code, out)
	}
	if v := res["supportedVersions"].([]any); v[0] != "2026-07-28" || !slices.Contains(v, any("2025-06-18")) {
		t.Errorf("supportedVersions = %v", v)
	}
	if info := res["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any); info["name"] != "acme" {
		t.Errorf("serverInfo = %v", info)
	}

	code, out = modern(t, srv, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{`+modernMeta+`}}`, modernHeaders("tools/list", ""))
	res, _ = out["result"].(map[string]any)
	if code != 200 || res["resultType"] != "complete" || res["ttlMs"] == nil || len(res["tools"].([]any)) != 2 {
		t.Errorf("tools/list = %d %v", code, out)
	}

	code, out = modern(t, srv, modernCall("things_get", `{"id":"a"}`), modernHeaders("tools/call", "=?base64?dGhpbmdzX2dldA==?="))
	res, _ = out["result"].(map[string]any)
	if code != 200 || res["resultType"] != "complete" || res["structuredContent"].(map[string]any)["id"] != "ana:a" || len(seen.events) != 1 {
		t.Errorf("tools/call = %d %v, audited %d", code, out, len(seen.events))
	}
}

func TestAModernRequestIsRefusedWhenItsHeadersOrMetaDoNotHold(t *testing.T) {
	srv, seen := serve(t, Options{}, echo)
	call := modernCall("things_get", `{}`)
	without := func(h map[string]string, name string) map[string]string { delete(h, name); return h }
	for name, c := range map[string]struct {
		body    string
		headers map[string]string
		status  int
		code    float64
	}{
		"no version header":      {call, without(modernHeaders("tools/call", "things_get"), "MCP-Protocol-Version"), 400, -32020},
		"no method header":       {call, without(modernHeaders("tools/call", "things_get"), "Mcp-Method"), 400, -32020},
		"no name header":         {call, modernHeaders("tools/call", ""), 400, -32020},
		"another tool's name":    {call, modernHeaders("tools/call", "things_drop"), 400, -32020},
		"another method":         {call, modernHeaders("tools/list", "things_get"), 400, -32020},
		"a broken base64 name":   {call, modernHeaders("tools/call", "=?base64?%%?="), 400, -32020},
		"a header but no _meta":  {`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, modernHeaders("tools/list", ""), 400, codeInvalidParams},
		"no capabilities":        {`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, modernHeaders("tools/list", ""), 400, codeInvalidParams},
		"a method taken out":     {`{"jsonrpc":"2.0","id":1,"method":"ping","params":{` + modernMeta + `}}`, modernHeaders("ping", ""), 404, codeMethodNotFound},
		"an unknown tool":        {modernCall("nope", `{}`), modernHeaders("tools/call", "nope"), 200, codeInvalidParams},
		"a version not spoken":   {strings.ReplaceAll(call, "2026-07-28", "2099-01-01"), map[string]string{"MCP-Protocol-Version": "2099-01-01", "Mcp-Method": "tools/call", "Mcp-Name": "things_get"}, 400, -32022},
		"a mismatch of versions": {call, map[string]string{"MCP-Protocol-Version": "2025-06-18", "Mcp-Method": "tools/call", "Mcp-Name": "things_get"}, 400, -32020},
	} {
		status, out := modern(t, srv, c.body, c.headers)
		e, _ := out["error"].(map[string]any)
		if status != c.status || e["code"] != c.code || out["id"] == nil {
			t.Errorf("%s = %d %v, want %d with %v", name, status, out, c.status, c.code)
		}
		if c.code == -32022 {
			data, _ := e["data"].(map[string]any)
			if data["requested"] != "2099-01-01" || len(data["supported"].([]any)) != 3 {
				t.Errorf("%s names %v", name, data)
			}
		}
	}
	if len(seen.events) != 0 {
		t.Errorf("a refused request reached a tool: %v", seen.events)
	}
}

func TestBadArgumentsAreAToolErrorTheModelCanFixInTheModernRevision(t *testing.T) {
	srv, _ := serve(t, Options{}, echo)
	code, out := modern(t, srv, modernCall("things_get", `{"views":"many"}`), modernHeaders("tools/call", "things_get"))
	res, _ := out["result"].(map[string]any)
	if code != 200 || res["isError"] != true || res["resultType"] != "complete" {
		t.Fatalf("%d %v, want an isError result", code, out)
	}
}

func TestOnlyANamedOriginMayCall(t *testing.T) {
	srv, _ := serve(t, Options{Origins: []string{"https://ide.example"}, Resource: &Resource{URL: "https://api.example/mcp"}}, echo)
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for origin, want := range map[string]int{"": 200, "https://ide.example": 200, "https://api.example": 200, "https://evil.example": 403, "null": 403, srv.URL: 403} {
		h := map[string]string{}
		if origin != "" {
			h["Origin"] = origin
		}
		if code, out := modern(t, srv, list, h); code != want {
			t.Errorf("Origin %q = %d %v, want %d", origin, code, out, want)
		}
	}
}

func TestTraceContextInMetaReachesTheObserverUnlessAHeaderCarriesOne(t *testing.T) {
	var got string
	srv, _ := serve(t, Options{Auth: kernel.AuthenticatorFunc(func(ctx context.Context, c kernel.Call) (context.Context, error) {
		got = c.Header.Get("traceparent")
		return ana.Authenticate(ctx, c)
	})}, echo)
	body := strings.Replace(modernCall("things_get", `{}`), `"_meta":{`, `"_meta":{"traceparent":"00-meta-01",`, 1)
	modern(t, srv, body, modernHeaders("tools/call", "things_get"))
	if got != "00-meta-01" {
		t.Errorf("traceparent = %q, want the one in _meta", got)
	}
	h := modernHeaders("tools/call", "things_get")
	h["traceparent"] = "00-header-01"
	modern(t, srv, body, h)
	if got != "00-header-01" {
		t.Errorf("traceparent = %q, want the header's", got)
	}
}

func TestAToolOverItsRateAnswersAToolErrorAndIsAudited(t *testing.T) {
	a := &audit{}
	m, err := NewMux(Options{Auth: ana, Timeout: time.Second, Audit: a.record, Limiter: kernel.NewMemoryLimiter()})
	if err != nil {
		t.Fatal(err)
	}
	limited := thing
	limited.Rule = kernel.Rule{Rates: []kernel.Rate{{Calls: 1, Window: time.Minute, Per: kernel.PerCaller}}}
	Register(m, limited, echo)
	srv := httptest.NewServer(m)
	defer srv.Close()
	post(t, srv, "ana", call("things_get", `{}`))
	_, out := post(t, srv, "ana", call("things_get", `{}`))
	res, _ := out["result"].(map[string]any)
	if text := fmt.Sprint(res["content"]); res["isError"] != true || !strings.Contains(text, "try again in 60s") || len(a.events) != 2 {
		t.Errorf("the second call = %v, audited %d", out, len(a.events))
	}
	bare, _ := NewMux(Options{Auth: ana, Timeout: time.Second, Audit: a.record})
	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, "no Limiter") {
			t.Errorf("panic = %q", p)
		}
	}()
	Register(bare, limited, echo)
}

func TestAToolOverItsInFlightCapAnswersAToolErrorUntilTheRunningCallEnds(t *testing.T) {
	a := &audit{}
	m, err := NewMux(Options{Auth: ana, Timeout: 10 * time.Second, Audit: a.record})
	if err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}, 1), make(chan struct{})
	capped := thing
	capped.Rule = kernel.Rule{Caps: []kernel.Cap{{Calls: 1, Per: kernel.PerCaller}}}
	Register(m, capped, func(ctx context.Context, in *testpb.Thing) (*testpb.Thing, error) {
		started <- struct{}{}
		<-finish
		return echo(ctx, in)
	})
	srv := httptest.NewServer(m)
	defer srv.Close()
	first := make(chan map[string]any, 1)
	go func() {
		_, out := post(t, srv, "ana", call("things_get", `{}`))
		first <- out
	}()
	<-started
	_, out := post(t, srv, "ana", call("things_get", `{}`))
	res, _ := out["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), "already running") {
		t.Errorf("a second call while the first runs = %v", out)
	}
	close(finish)
	if res, _ := (<-first)["result"].(map[string]any); res["isError"] == true {
		t.Errorf("the running call = %v", res)
	}
	_, out = post(t, srv, "ana", call("things_get", `{}`))
	if res, _ := out["result"].(map[string]any); res["isError"] == true {
		t.Errorf("a call after the first ended = %v", out)
	}
}
