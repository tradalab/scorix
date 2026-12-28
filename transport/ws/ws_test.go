package ws

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
)

type text = wrapperspb.StringValue

var signedIn = kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
	who, ok := strings.CutPrefix(call.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, fault.New(fault.CodeUnauthenticated, "sign in first")
	}
	return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: who}), nil
})

type fixture struct {
	h      *Handler
	url    string
	ended  chan error
	server *httptest.Server
}

func start(t *testing.T, rule kernel.Rule, opt Options) *fixture {
	t.Helper()
	return startCapped(t, rule, opt, 0)
}

func startCapped(t *testing.T, rule kernel.Rule, opt Options, most int) *fixture {
	t.Helper()
	m, err := scorixconnect.NewMux(scorixconnect.Options{Auth: signedIn, Timeout: 10 * time.Second, ReadMaxBytes: most})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{ended: make(chan error, 8)}
	scorixconnect.BidiStream(m, "/t.S/Chat", rule, func(ctx context.Context, recv func() (*text, error), send func(*text) error) error {
		p, _ := kernel.PrincipalFrom(ctx)
		for {
			in, err := recv()
			if errors.Is(err, io.EOF) {
				return send(wrapperspb.String("bye"))
			}
			if err != nil {
				f.ended <- ctx.Err()
				return err
			}
			if err := send(wrapperspb.String(p.ID + ":" + in.Value)); err != nil {
				return err
			}
		}
	})
	scorixconnect.ServerStream(m, "/t.S/Watch", rule, func(_ context.Context, in *text, send func(*text) error) error {
		if in.Value == "bad" {
			return fault.New(fault.CodeInvalid, "no such topic")
		}
		for _, s := range []string{"a", "b"} {
			if err := send(wrapperspb.String(in.Value + s)); err != nil {
				return err
			}
		}
		return nil
	})
	scorixconnect.Unary(m, "/t.S/Get", rule, func(_ context.Context, in *text) (*text, error) { return in, nil })
	opt.Mux = m
	if f.h, err = New(opt); err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewServer(f.h)
	t.Cleanup(f.server.Close)
	f.url = "ws" + strings.TrimPrefix(f.server.URL, "http")
	return f
}

func (f *fixture) dial(t *testing.T, method string, header http.Header, protocols ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	d := websocket.Dialer{Subprotocols: protocols}
	c, res, err := d.Dial(f.url+"/t.S/"+method, header)
	if err == nil {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, res, err
}

func (f *fixture) open(t *testing.T, method string) *websocket.Conn {
	t.Helper()
	c, _, err := f.dial(t, method, nil, Subprotocol, "bearer.ana")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func say(t *testing.T, c *websocket.Conn, frame string) {
	t.Helper()
	if err := c.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		t.Fatal(err)
	}
}

func hear(t *testing.T, c *websocket.Conn, want string) {
	t.Helper()
	_, raw, err := c.ReadMessage()
	if err != nil || strings.TrimSpace(string(raw)) != want {
		t.Fatalf("frame = %s, %v, want %s", raw, err, want)
	}
}

func closes(t *testing.T, c *websocket.Conn, code int) {
	t.Helper()
	_, raw, err := c.ReadMessage()
	if !websocket.IsCloseError(err, code) {
		t.Fatalf("got %s, %v, want close code %d", raw, err, code)
	}
}

func TestAPageHoldsAStreamItReadsAndWrites(t *testing.T) {
	c := start(t, kernel.Rule{}, Options{}).open(t, "Chat")
	if c.Subprotocol() != Subprotocol {
		t.Errorf("subprotocol = %q; the access token must never be echoed", c.Subprotocol())
	}
	for _, s := range []string{"one", "two"} {
		say(t, c, `{"message":"`+s+`"}`)
		hear(t, c, `{"message":"ana:`+s+`"}`)
	}
	say(t, c, `{"end":{}}`)
	hear(t, c, `{"message":"bye"}`)
	hear(t, c, `{"end":{}}`)
	closes(t, c, websocket.CloseNormalClosure)
}

func TestAServerStreamStartsOnItsOneMessageWithoutAnEnd(t *testing.T) {
	c := start(t, kernel.Rule{}, Options{}).open(t, "Watch")
	say(t, c, `{"message":"x"}`)
	hear(t, c, `{"message":"xa"}`)
	hear(t, c, `{"message":"xb"}`)
	hear(t, c, `{"end":{}}`)
	closes(t, c, websocket.CloseNormalClosure)
}

func TestAFailedStreamEndsWithItsCode(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{})
	for method, first := range map[string]string{"Watch": "bad"} {
		c := f.open(t, method)
		say(t, c, `{"message":"`+first+`"}`)
		_, raw, err := c.ReadMessage()
		if err != nil || !strings.Contains(string(raw), `"code":"invalid_argument"`) || !strings.Contains(string(raw), "no such topic") {
			t.Fatalf("frame = %s, %v", raw, err)
		}
		closes(t, c, CloseError)
	}
	c, _, err := f.dial(t, "Chat", nil, Subprotocol)
	if err != nil {
		t.Fatal(err)
	}
	if _, raw, err := c.ReadMessage(); err != nil || !strings.Contains(string(raw), `"code":"unauthenticated"`) {
		t.Fatalf("an unsigned call got %s, %v", raw, err)
	}
}

func TestTheContractHoldsOnASocketToo(t *testing.T) {
	f := start(t, kernel.Rule{Caps: []kernel.Cap{{Calls: 1, Per: kernel.PerCaller}}}, Options{})
	first := f.open(t, "Chat")
	say(t, first, `{"message":"hi"}`)
	hear(t, first, `{"message":"ana:hi"}`)
	second := f.open(t, "Chat")
	if _, raw, err := second.ReadMessage(); err != nil || !strings.Contains(string(raw), `"code":"resource_exhausted"`) {
		t.Fatalf("a second stream got %s, %v", raw, err)
	}
}

func TestOnlyAnAllowedOriginMayConnect(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{Origins: []string{"https://app.example"}})
	for origin, ok := range map[string]bool{"https://app.example": true, f.server.URL: true, "https://evil.example": false, "null": false} {
		_, res, err := f.dial(t, "Chat", http.Header{"Origin": {origin}}, Subprotocol)
		if (err == nil) != ok || (!ok && res.StatusCode != http.StatusForbidden) {
			t.Errorf("%s: err = %v, want allowed %v", origin, err, ok)
		}
	}
}

func TestWhatIsNoStreamIsRefusedBeforeTheUpgrade(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{})
	for method, want := range map[string]int{"Get": http.StatusBadRequest, "Nope": http.StatusNotFound} {
		if _, res, err := f.dial(t, method, nil); err == nil || res.StatusCode != want {
			t.Errorf("%s: %v, want %d", method, err, want)
		}
	}
	res, err := http.Get(f.server.URL + "/t.S/Chat")
	if err != nil || res.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("a plain GET = %v, %v", res, err)
	}
}

func TestAClientThatLeavesEndsTheHandler(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{})
	c := f.open(t, "Chat")
	say(t, c, `{"message":"hi"}`)
	hear(t, c, `{"message":"ana:hi"}`)
	_ = c.Close()
	select {
	case <-f.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("the handler still waits for a client that left")
	}
}

func TestASilentClientIsDroppedAndALiveOneIsNot(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{KeepAlive: 100 * time.Millisecond})
	alive := f.open(t, "Chat")
	go func() {
		time.Sleep(600 * time.Millisecond)
		_ = alive.WriteMessage(websocket.TextMessage, []byte(`{"message":"still"}`))
	}()
	hear(t, alive, `{"message":"ana:still"}`)

	silent := f.open(t, "Chat")
	silent.SetPingHandler(func(string) error { return nil })
	go func() { _, _, _ = silent.ReadMessage() }()
	select {
	case <-f.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("a client that answers no ping keeps its stream")
	}
}

func TestAMalformedFrameClosesTheSocket(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{})
	for _, bad := range []string{`hello`, `{}`, `{"message":"a","end":{}}`} {
		c := f.open(t, "Chat")
		say(t, c, bad)
		closes(t, c, websocket.CloseUnsupportedData)
	}
}

func TestCloseSendsEveryClientElsewhereAndTakesNoMore(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{})
	c := f.open(t, "Chat")
	say(t, c, `{"message":"hi"}`)
	hear(t, c, `{"message":"ana:hi"}`)
	f.h.Close()
	closes(t, c, websocket.CloseGoingAway)
	late := f.open(t, "Chat")
	closes(t, late, websocket.CloseGoingAway)
}

func TestAClientThatNeverSendsTheOneMessageLosesItsSocketEvenIfItAnswersPings(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{KeepAlive: 50 * time.Millisecond})
	f.h.firstWait = 300 * time.Millisecond
	c, _, err := f.dial(t, "Watch", nil, Subprotocol)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for err == nil {
		_, _, err = c.ReadMessage()
	}
	if nerr, ok := errors.AsType[net.Error](err); ok && nerr.Timeout() {
		t.Fatal("an unsigned client holds a socket for as long as it likes")
	}
}

func TestCloseDoesNotWaitForStuckClientsOneByOne(t *testing.T) {
	f := start(t, kernel.Rule{}, Options{})
	const stuck, each = 4, 200 * time.Millisecond
	for range stuck {
		s := &socket{cancel: func() {}, control: func(int, []byte, time.Time) error { time.Sleep(each); return nil }}
		f.h.join(s)
	}
	began := time.Now()
	f.h.Close()
	if took := time.Since(began); took > 2*each {
		t.Errorf("closing %d stuck clients took %v", stuck, took)
	}
}

func TestASocketTakesAMessageAsLargeAsItsConnectMux(t *testing.T) {
	quoted := func(n int) string { return `"` + strings.Repeat("x", n-2) + `"` }
	for name, c := range map[string]struct {
		most, size int
		ok         bool
	}{
		"default, at the cap": {0, 4 << 20, true}, "default, past it": {0, 5 << 20, false}, "raised": {8 << 20, 5 << 20, true},
		"lowered": {100, 101, false}, "none": {-1, 5 << 20, true},
	} {
		t.Run(name, func(t *testing.T) {
			conn := startCapped(t, kernel.Rule{}, Options{}, c.most).open(t, "Chat")
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"message":`+quoted(c.size)+`}`)); err != nil && c.ok {
				t.Fatal(err)
			}
			_, raw, err := conn.ReadMessage()
			if ok := err == nil && strings.Contains(string(raw), "ana:xxx"); ok != c.ok {
				t.Errorf("answered = %v, %.120s %v", ok, raw, err)
			}
			if c.size == 101 && !strings.Contains(string(raw), "resource_exhausted") {
				t.Errorf("a message just past the cap ends with %s", raw)
			}
		})
	}
}
