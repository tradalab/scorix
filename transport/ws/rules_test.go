package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tradalab/scorix/kernel"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
	"github.com/tradalab/scorix/transport/internal/testpb"
	"github.com/tradalab/scorix/transport/mcp"
	"github.com/tradalab/scorix/transport/rest"
	"github.com/tradalab/scorix/validate"
)

var open = kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
	return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "u"}), nil
})

type ruleCase struct {
	Name string
	In   json.RawMessage
	Want []string
}

func ruleCases(t *testing.T) []ruleCase {
	t.Helper()
	raw, err := os.ReadFile("../../validate/testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []ruleCase
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func brief(vs []validate.Violation) []string {
	out := []string{}
	for _, v := range vs {
		out = append(out, strings.NewReplacer("maxClicks", "max_clicks", "byName", "by_name").Replace(v.Field)+" "+v.Rule)
	}
	return out
}

func linkServer(t *testing.T, rule kernel.Rule, ran *int) (*httptest.Server, *scorixconnect.Conn) {
	t.Helper()
	fn := func(_ context.Context, in *testpb.Link) (*testpb.Link, error) { *ran++; return in, nil }
	replay, err := kernel.NewMemoryReplay(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c, err := scorixconnect.NewMux(scorixconnect.Options{Auth: open, Timeout: 5 * time.Second, Replay: replay})
	if err != nil {
		t.Fatal(err)
	}
	scorixconnect.Unary(c, "/t.L/Save", rule, fn)
	scorixconnect.ServerStream(c, "/t.L/Watch", rule, func(ctx context.Context, in *testpb.Link, send func(*testpb.Link) error) error {
		*ran++
		return send(in)
	})
	each := func(recv func() (*testpb.Link, error)) error {
		for {
			_, err := recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			*ran++
		}
	}
	scorixconnect.ClientStream(c, "/t.L/Load", kernel.Rule{}, func(_ context.Context, recv func() (*testpb.Link, error)) (*testpb.Link, error) {
		return &testpb.Link{}, each(recv)
	})
	scorixconnect.BidiStream(c, "/t.L/Chat", kernel.Rule{}, func(_ context.Context, recv func() (*testpb.Link, error), _ func(*testpb.Link) error) error {
		return each(recv)
	})
	r, err := rest.NewMux(rest.Options{Auth: open, Timeout: 5 * time.Second, Replay: replay})
	if err != nil {
		t.Fatal(err)
	}
	rest.Handle(r, rest.Route{Method: "POST", Path: "/links", Procedure: "/t.L/Save", Body: "*", Rule: rule}, fn)
	m, err := mcp.NewMux(mcp.Options{Auth: open, Timeout: 5 * time.Second, Audit: func(context.Context, mcp.Event) {}})
	if err != nil {
		t.Fatal(err)
	}
	mcp.Register(m, mcp.Tool{Name: "save", Procedure: "/t.L/Save", InputSchema: json.RawMessage(`{"type":"object"}`)}, fn)
	h, err := New(Options{Mux: c})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/t.L/", c)
	mux.Handle("/links", r)
	mux.Handle("/mcp", m)
	mux.Handle("/ws/", http.StripPrefix("/ws", h))
	tunnel, err := NewTunnel(TunnelOptions{Mux: c})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/tunnel", tunnel)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, scorixconnect.Dial(srv.URL, scorixconnect.ConnOptions{})
}

func postJSON(t *testing.T, url string, body []byte, key string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

func TestEveryTransportRefusesTheSameBrokenRulesBeforeTheHandler(t *testing.T) {
	ran := 0
	srv, conn := linkServer(t, kernel.Rule{}, &ran)
	tunneled := scorixconnect.Dial(srv.URL, scorixconnect.ConnOptions{HTTPClient: NewClient(srv.URL+"/tunnel", ClientOptions{})})
	for _, c := range ruleCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			in := &testpb.Link{}
			if err := protojson.Unmarshal(c.In, in); err != nil {
				t.Fatal(err)
			}
			calls := map[string]func() []string{
				"rest": func() []string {
					status, raw := postJSON(t, srv.URL+"/links", c.In, "")
					if want := map[bool]int{true: 200, false: 400}[len(c.Want) == 0]; status != want {
						t.Errorf("rest status = %d %s, want %d", status, raw, want)
					}
					var body struct{ Fields []validate.Violation }
					_ = json.Unmarshal(raw, &body)
					return brief(body.Fields)
				},
				"connect": func() []string {
					_, err := scorixconnect.Call[testpb.Link, testpb.Link](t.Context(), conn, "/t.L/Save", in)
					if len(c.Want) > 0 && connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Errorf("connect error = %v", err)
					}
					return brief(scorixconnect.Violations(err))
				},
				"tunnel": func() []string {
					_, err := scorixconnect.Call[testpb.Link, testpb.Link](t.Context(), tunneled, "/t.L/Save", in)
					if len(c.Want) > 0 && connect.CodeOf(err) != connect.CodeInvalidArgument {
						t.Errorf("tunnel error = %v", err)
					}
					return brief(scorixconnect.Violations(err))
				},
				"server stream": func() []string {
					return brief(scorixconnect.Violations(scorixconnect.Stream(t.Context(), conn, "/t.L/Watch", in, func(*testpb.Link) error { return nil })))
				},
				"client stream": func() []string {
					sent := false
					_, err := scorixconnect.CallClientStream[testpb.Link, testpb.Link](t.Context(), conn, "/t.L/Load", func() (*testpb.Link, error) {
						if sent {
							return nil, io.EOF
						}
						sent = true
						return in, nil
					})
					return brief(scorixconnect.Violations(err))
				},
			}
			for name, call := range calls {
				before := ran
				if got := call(); !slices.Equal(got, c.Want) {
					t.Errorf("%s refused %v, want %v", name, got, c.Want)
				}
				if handled := ran > before; handled != (len(c.Want) == 0) {
					t.Errorf("%s: the handler ran = %v", name, handled)
				}
			}
			before := ran
			_, raw := postJSON(t, srv.URL+"/mcp", []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save","arguments":`+string(c.In)+`}}`), "")
			if isError := bytes.Contains(raw, []byte(`"isError":true`)); isError != (len(c.Want) > 0) || (ran > before) == isError {
				t.Errorf("mcp: %s", raw)
			}
			before = ran
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/t.L/Chat", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"message":`+string(c.In)+`}`))
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"end":{}}`))
			_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, raw, err = ws.ReadMessage()
			if refused := bytes.Contains(raw, []byte("invalid_argument")); err != nil || refused != (len(c.Want) > 0) || (ran > before) == refused {
				t.Errorf("ws: %s %v", raw, err)
			}
		})
	}
}

func TestARefusedRequestTakesNoPlaceAndIsNotTheOutcomeOfItsIdempotencyKey(t *testing.T) {
	ran := 0
	srv, _ := linkServer(t, kernel.Rule{Replay: true, Caps: []kernel.Cap{{Calls: 1, Per: kernel.PerCaller}}}, &ran)
	good := []byte(`{"url":"https://a.vn","rank":1,"color":"COLOR_RED"}`)
	for _, path := range []string{"/links", "/t.L/Save"} {
		for range 3 {
			if status, raw := postJSON(t, srv.URL+path, []byte(`{}`), "k"+path); status != http.StatusBadRequest {
				t.Fatalf("%s: %d %s", path, status, raw)
			}
		}
		if status, raw := postJSON(t, srv.URL+path, good, "k"+path); status != http.StatusOK {
			t.Fatalf("%s after a refusal: %d %s", path, status, raw)
		}
	}
	if ran != 2 {
		t.Fatalf("the handler ran %d times", ran)
	}
}

func TestACallerWithoutPermissionDoesNotLearnTheRules(t *testing.T) {
	deny := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return errors.New("no") })
	r, err := rest.NewMux(rest.Options{Auth: open, Timeout: time.Second, Policy: deny})
	if err != nil {
		t.Fatal(err)
	}
	rest.Handle(r, rest.Route{Method: "POST", Path: "/links", Body: "*", Rule: kernel.Rule{Permission: "links.write"}}, func(_ context.Context, in *testpb.Link) (*testpb.Link, error) { return in, nil })
	srv := httptest.NewServer(r)
	defer srv.Close()
	if status, raw := postJSON(t, srv.URL+"/links", []byte(`{}`), ""); status == http.StatusBadRequest || bytes.Contains(raw, []byte("required")) {
		t.Fatalf("%d %s", status, raw)
	}
}
