package mcpcore

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"
)

func modern(id int, method string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{metaVersion: ModernVersion, metaCapabilities: map[string]any{}, metaClient: map[string]any{"name": "probe-" + method}}
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

func TestOneServerAnswersBothErasOnOnePipe(t *testing.T) {
	var client string
	s := New(Options{Name: "acme", Tools: []Tool{{Name: "who", Schema: Obj(map[string]any{"n": IntProp("a number")}), Run: func(ctx context.Context, _ Args, out io.Writer) error {
		client = ClientName(ctx)
		_, err := io.WriteString(out, `{}`)
		return err
	}}}})
	send, next := served(t, s)

	send(modern(1, "server/discover", nil))
	res := next()["result"].(map[string]any)
	if v := res["supportedVersions"].([]any); v[0] != ModernVersion || !slices.Contains(v, any("2025-06-18")) || res["ttlMs"] != 0.0 {
		t.Fatalf("discover = %v", res)
	}
	if res["_meta"].(map[string]any)[metaServer].(map[string]any)["name"] != "acme" {
		t.Errorf("discover does not name the server: %v", res)
	}

	send(modern(2, "tools/call", map[string]any{"name": "who"}))
	if res := next()["result"].(map[string]any); res["resultType"] != "complete" || client != "probe-tools/call" {
		t.Errorf("modern call = %v by %q", res, client)
	}

	send(modern(3, "tools/call", map[string]any{"name": "who", "arguments": map[string]any{"n": "x"}}))
	if res, _ := next()["result"].(map[string]any); res["isError"] != true || res["resultType"] != "complete" {
		t.Errorf("bad arguments = %v, want an isError result", res)
	}

	send(modern(4, "ping", nil))
	if e, _ := next()["error"].(map[string]any); e["code"] != float64(CodeMethodNotFound) {
		t.Errorf("ping = %v, want method not found", e)
	}

	old := modern(5, "tools/list", nil)
	old["params"].(map[string]any)["_meta"].(map[string]any)[metaVersion] = "1900-01-01"
	send(old)
	if e, _ := next()["error"].(map[string]any); e["code"] != float64(CodeUnsupportedVersion) || e["data"].(map[string]any)["requested"] != "1900-01-01" {
		t.Errorf("an unknown version = %v", e)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": "older"}}})
	if res := next()["result"].(map[string]any); res["protocolVersion"] != "2025-06-18" || res["resultType"] != nil {
		t.Errorf("initialize = %v", res)
	}
	send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "who"}})
	if res := next()["result"].(map[string]any); res["resultType"] != nil || client != "older" {
		t.Errorf("legacy call = %v by %q", res, client)
	}

}

func TestACancelledModernCallIsNeverAnswered(t *testing.T) {
	running := make(chan struct{})
	s := New(Options{Tools: []Tool{{Name: "slow", Run: func(ctx context.Context, _ Args, out io.Writer) error {
		close(running)
		<-ctx.Done()
		_, _ = io.WriteString(out, `{}`)
		return ctx.Err()
	}}}})
	send, next := served(t, s)
	send(modern(1, "tools/call", map[string]any{"name": "slow"}))
	<-running
	send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 1}})
	for len(s.Running()) > 0 {
		time.Sleep(time.Millisecond)
	}
	send(modern(2, "tools/list", nil))
	if m := next(); m["id"] != 2.0 {
		t.Fatalf("got %v, want only the answer to request 2", m)
	}
}
