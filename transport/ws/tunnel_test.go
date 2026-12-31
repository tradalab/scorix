package ws

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
)

type tunnelFixture struct {
	url      string
	upgrades atomic.Int32
	release  chan struct{}
	entered  chan struct{}
	stopped  chan error
	hold     chan struct{}
	held     atomic.Bool
	served   chan struct{}
	current  atomic.Pointer[Tunnel]
	opt      TunnelOptions
	mux      *scorixconnect.Mux
}

func startTunnel(t *testing.T, opt TunnelOptions) *tunnelFixture {
	t.Helper()
	return startTunnelCapped(t, opt, 0)
}

func startTunnelCapped(t *testing.T, opt TunnelOptions, most int) *tunnelFixture {
	t.Helper()
	m, err := scorixconnect.NewMux(scorixconnect.Options{Auth: signedIn, Timeout: 10 * time.Second, ReadMaxBytes: most})
	if err != nil {
		t.Fatal(err)
	}
	f := &tunnelFixture{release: make(chan struct{}), hold: make(chan struct{}), entered: make(chan struct{}, 8), stopped: make(chan error, 8), served: make(chan struct{}, 8), mux: m}
	scorixconnect.Unary(m, "/t.S/Who", kernel.Rule{}, func(ctx context.Context, in *text) (*text, error) {
		p, _ := kernel.PrincipalFrom(ctx)
		return wrapperspb.String(p.ID + ":" + in.Value), nil
	})
	scorixconnect.Unary(m, "/t.S/Wait", kernel.Rule{}, func(ctx context.Context, in *text) (*text, error) {
		f.entered <- struct{}{}
		select {
		case <-f.release:
			return in, nil
		case <-ctx.Done():
			f.stopped <- ctx.Err()
			return nil, ctx.Err()
		}
	})
	scorixconnect.Unary(m, "/t.S/Missing", kernel.Rule{}, func(context.Context, *text) (*text, error) {
		return nil, fault.New(fault.CodeNotFound, "no such thing")
	})
	scorixconnect.Unary(m, "/t.S/Panic", kernel.Rule{}, func(_ context.Context, in *text) (*text, error) {
		if in.Value == "abort" {
			panic(http.ErrAbortHandler)
		}
		panic("private detail")
	})
	scorixconnect.ServerStream(m, "/t.S/Watch", kernel.Rule{}, func(context.Context, *text, func(*text) error) error { return nil })
	opt.Mux = m
	f.opt = opt
	f.swap(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tunnel" {
			http.NotFound(w, r)
			return
		}
		f.upgrades.Add(1)
		if f.held.Load() {
			<-f.hold
		}
		f.current.Load().ServeHTTP(w, r)
		f.served <- struct{}{}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { f.current.Load().Close() })
	f.url = srv.URL
	return f
}

func (f *tunnelFixture) swap(t *testing.T) {
	t.Helper()
	next, err := NewTunnel(f.opt)
	if err != nil {
		t.Fatal(err)
	}
	if old := f.current.Swap(next); old != nil {
		old.Close()
	}
}

func (f *tunnelFixture) conn(t *testing.T, path string, opt ClientOptions, header func(context.Context, http.Header)) *scorixconnect.Conn {
	t.Helper()
	if opt.Header == nil {
		opt.Header = http.Header{"Authorization": {"Bearer ana"}}
	}
	c := NewClient(f.url+path, opt)
	t.Cleanup(func() { _ = c.Close() })
	return scorixconnect.Dial(f.url, scorixconnect.ConnOptions{HTTPClient: c, Header: header})
}

func call(t *testing.T, c *scorixconnect.Conn, method, in string) (string, error) {
	t.Helper()
	got, err := scorixconnect.Call[text, text](t.Context(), c, "/t.S/"+method, wrapperspb.String(in))
	if err != nil {
		return "", err
	}
	return got.Value, nil
}

func TestManyCallsShareOneSocketAndCarryTheUpgradeHeadersUnderTheirOwn(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if got, err := call(t, c, "Who", "x"); err != nil || got != "ana:x" {
				t.Errorf("call %d = %q, %v", i, got, err)
			}
		})
	}
	wg.Wait()
	if n := f.upgrades.Load(); n != 1 {
		t.Fatalf("%d upgrades, want one socket", n)
	}
	own := f.conn(t, "/tunnel", ClientOptions{}, func(_ context.Context, h http.Header) { h.Set("Authorization", "Bearer bob") })
	if got, err := call(t, own, "Who", "y"); err != nil || got != "bob:y" {
		t.Fatalf("a call's own header = %q, %v", got, err)
	}
}

func TestACallIsAnsweredWhileAnotherOnTheSameSocketStillWaits(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	waited := make(chan error, 1)
	go func() {
		_, err := call(t, c, "Wait", "w")
		waited <- err
	}()
	<-f.entered
	if got, err := call(t, c, "Who", "q"); err != nil || got != "ana:q" {
		t.Fatalf("quick call = %q, %v", got, err)
	}
	select {
	case err := <-waited:
		t.Fatalf("the waiting call ended early: %v", err)
	default:
	}
	close(f.release)
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
}

func TestACallKeepsTheCodeOfItsHandlerAndOfItsGates(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	if _, err := call(t, f.conn(t, "/tunnel", ClientOptions{}, nil), "Missing", ""); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("handler error = %v", err)
	}
	anon := f.conn(t, "/tunnel", ClientOptions{Header: http.Header{}}, nil)
	if _, err := call(t, anon, "Who", ""); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("no token = %v", err)
	}
}

func TestARefusedUpgradeReadsAsTheCodeOfItsStatus(t *testing.T) {
	f := startTunnel(t, TunnelOptions{Admit: func(r *http.Request) error {
		if r.Header.Get("Authorization") != "Bearer ana" {
			return errors.New("unknown token")
		}
		return nil
	}})
	bad := f.conn(t, "/tunnel", ClientOptions{Header: http.Header{"Authorization": {"Bearer eve"}}}, nil)
	if _, err := call(t, bad, "Who", ""); connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("refused token = %v", err)
	}
	if _, err := call(t, f.conn(t, "/elsewhere", ClientOptions{}, nil), "Who", ""); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("no tunnel = %v", err)
	}
	if got, err := call(t, f.conn(t, "/tunnel", ClientOptions{}, nil), "Who", "ok"); err != nil || got != "ana:ok" {
		t.Fatalf("admitted = %q, %v", got, err)
	}
}

func TestACallerThatGivesUpStopsItsHandler(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-f.entered
		cancel()
	}()
	_, err := scorixconnect.Call[text, text](ctx, c, "/t.S/Wait", wrapperspb.String(""))
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("given up = %v", err)
	}
	select {
	case <-f.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("the handler kept running after its caller left")
	}
}

func TestADroppedSocketFailsItsCallsAndTheNextCallOpensANewOne(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	waited := make(chan error, 1)
	go func() {
		_, err := call(t, c, "Wait", "")
		waited <- err
	}()
	<-f.entered
	f.swap(t)
	select {
	case err := <-waited:
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("call on a dropped socket = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the call on a dropped socket never ended")
	}
	if got, err := call(t, c, "Who", "again"); err != nil || got != "ana:again" {
		t.Fatalf("after the drop = %q, %v", got, err)
	}
	if n := f.upgrades.Load(); n != 2 {
		t.Fatalf("%d upgrades, want 2", n)
	}
}

func TestASocketRunsAtMostItsCallsAtOnce(t *testing.T) {
	f := startTunnel(t, TunnelOptions{MaxCalls: 1})
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	go func() { _, _ = call(t, c, "Wait", "") }()
	<-f.entered
	if _, err := call(t, c, "Who", ""); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("one call too many = %v", err)
	}
	close(f.release)
}

func TestATunnelCarriesNoStream(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	err := scorixconnect.Stream(t.Context(), c, "/t.S/Watch", wrapperspb.String(""), func(*text) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "transport/ws: a tunnel carries unary Connect calls") {
		t.Fatalf("stream through the client = %v", err)
	}
	d := websocket.Dialer{Subprotocols: []string{TunnelSubprotocol}}
	ws, _, err := d.Dial("ws"+strings.TrimPrefix(f.url, "http")+"/tunnel", http.Header{"Authorization": {"Bearer ana"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	raw, _ := encodeFrame(kindRequest, 7, tunnelRequest{Method: "POST", Path: "/t.S/Watch", Header: http.Header{"Content-Type": {"application/json"}}}, []byte(`{}`))
	_ = ws.WriteMessage(websocket.BinaryMessage, raw)
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, reply, err := ws.ReadMessage()
	var head tunnelResponse
	if err == nil {
		_, _, _, err = decodeFrame(reply, &head)
	}
	if err != nil || head.Status != http.StatusBadRequest {
		t.Fatalf("stream sent raw = %d, %v", head.Status, err)
	}
}

func TestAnUpgradeWithoutTheTunnelSubprotocolOrFromAnotherOriginIsRefused(t *testing.T) {
	f := startTunnel(t, TunnelOptions{Origins: []string{"https://ok.example"}})
	url := "ws" + strings.TrimPrefix(f.url, "http") + "/tunnel"
	if _, res, err := websocket.DefaultDialer.Dial(url, nil); err == nil || res == nil || res.StatusCode != http.StatusBadRequest {
		t.Fatalf("no subprotocol = %v", err)
	}
	d := websocket.Dialer{Subprotocols: []string{TunnelSubprotocol}}
	if _, res, err := d.Dial(url, http.Header{"Origin": {"https://evil.example"}}); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("another origin = %v", err)
	}
	ws, _, err := d.Dial(url, http.Header{"Origin": {"https://ok.example"}})
	if err != nil {
		t.Fatalf("a listed origin = %v", err)
	}
	_ = ws.Close()
}

func TestACallOverEitherSidesCapFailsAloneAndTheSocketStays(t *testing.T) {
	big := rand.Text()
	for len(big) < 256<<10 {
		big += rand.Text()
	}
	f := startTunnel(t, TunnelOptions{})
	small := f.conn(t, "/tunnel", ClientOptions{ReadMaxBytes: 1 << 10}, nil)
	if _, err := call(t, small, "Who", big); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("a reply over the client cap = %v", err)
	}
	if got, err := call(t, small, "Who", "ok"); err != nil || got != "ana:ok" || f.upgrades.Load() != 1 {
		t.Fatalf("after a reply over the cap = %q, %v, %d upgrades", got, err, f.upgrades.Load())
	}
	capped := startTunnelCapped(t, TunnelOptions{}, 1<<10)
	c := capped.conn(t, "/tunnel", ClientOptions{}, nil)
	if _, err := call(t, c, "Who", strings.Repeat("y", 4<<10)); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("a request over the server cap = %v", err)
	}
	if got, err := call(t, c, "Who", "ok"); err != nil || got != "ana:ok" || capped.upgrades.Load() != 1 {
		t.Fatalf("after a request over the cap = %q, %v, %d upgrades", got, err, capped.upgrades.Load())
	}
}

func TestAClientThatSendsPastTheServerCapLosesItsSocket(t *testing.T) {
	capped := startTunnelCapped(t, TunnelOptions{}, 1<<10)
	d := websocket.Dialer{Subprotocols: []string{TunnelSubprotocol}}
	ws, _, err := d.Dial("ws"+strings.TrimPrefix(capped.url, "http")+"/tunnel", http.Header{"Authorization": {"Bearer ana"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	raw, _ := encodeFrame(kindRequest, 1, tunnelRequest{Path: "/t.S/Who", Header: http.Header{"Content-Type": {"application/json"}}}, []byte(strings.Repeat(" ", 256<<10)+`{}`))
	_ = ws.WriteMessage(websocket.BinaryMessage, raw)
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, reply, err := ws.ReadMessage(); err == nil {
		t.Fatalf("a request over the server cap was answered: %q", reply)
	}
}

func TestAHeadTooLongIsRefusedBeforeItIsSentAndTheSocketStays(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	var long atomic.Bool
	long.Store(true)
	c := f.conn(t, "/tunnel", ClientOptions{}, func(_ context.Context, h http.Header) {
		if long.Load() {
			h.Set("X-Long", strings.Repeat("z", tunnelHeadMax))
		}
	})
	if _, err := call(t, c, "Who", ""); connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "head is too long") {
		t.Fatalf("a head over the cap = %v", err)
	}
	long.Store(false)
	if got, err := call(t, c, "Who", "ok"); err != nil || got != "ana:ok" || f.upgrades.Load() != 1 {
		t.Fatalf("the next call = %q, %v, %d upgrades", got, err, f.upgrades.Load())
	}
}

func TestADialInFlightServesEveryWaiterAndNoneWaitsPastItsOwnDeadline(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	f.held.Store(true)
	c := f.conn(t, "/tunnel", ClientOptions{}, nil)
	first, cancel := context.WithCancel(t.Context())
	gaveUp := make(chan error, 1)
	go func() {
		_, err := scorixconnect.Call[text, text](first, c, "/t.S/Who", wrapperspb.String(""))
		gaveUp <- err
	}()
	patient := make(chan error, 1)
	go func() {
		_, err := call(t, c, "Who", "p")
		patient <- err
	}()
	short, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	begun := time.Now()
	if _, err := scorixconnect.Call[text, text](short, c, "/t.S/Who", wrapperspb.String("")); connect.CodeOf(err) != connect.CodeDeadlineExceeded || time.Since(begun) > 2*time.Second {
		t.Fatalf("a waiter with a short deadline = %v after %v", err, time.Since(begun))
	}
	cancel()
	if err := <-gaveUp; connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("the caller that started the dial = %v", err)
	}
	close(f.hold)
	if err := <-patient; err != nil {
		t.Fatalf("a waiter after the first caller left = %v", err)
	}
	if n := f.upgrades.Load(); n != 1 {
		t.Fatalf("%d upgrades, want one dial shared", n)
	}
}

func TestCloseDropsASocketWhoseClientNeverAnswersTheClose(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	d := websocket.Dialer{Subprotocols: []string{TunnelSubprotocol}}
	ws, _, err := d.Dial("ws"+strings.TrimPrefix(f.url, "http")+"/tunnel", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	tunnel := f.current.Load()
	for {
		tunnel.mu.Lock()
		joined := len(tunnel.live) > 0
		tunnel.mu.Unlock()
		if joined {
			break
		}
		time.Sleep(time.Millisecond)
	}
	tunnel.Close()
	select {
	case <-f.served:
	case <-time.After(lingerWait + 3*time.Second):
		t.Fatal("the socket outlived Close")
	}
}

func TestEveryCallPassesTheShedItIsGiven(t *testing.T) {
	shed := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Busy") != "" {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	f := startTunnel(t, TunnelOptions{Shed: shed})
	busy := f.conn(t, "/tunnel", ClientOptions{Header: http.Header{"Authorization": {"Bearer ana"}, "X-Busy": {"1"}}}, nil)
	if _, err := call(t, busy, "Who", ""); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("a shed call = %v", err)
	}
	if got, err := call(t, f.conn(t, "/tunnel", ClientOptions{}, nil), "Who", "ok"); err != nil || got != "ana:ok" {
		t.Fatalf("a call the shed lets in = %q, %v", got, err)
	}
}

func TestAServerThatRepliesPastTheClientCapLosesTheSocket(t *testing.T) {
	up := websocket.Upgrader{Subprotocols: []string{TunnelSubprotocol}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		_, id, _, _ := decodeFrame(raw, nil)
		reply, _ := encodeFrame(kindResponse, id, tunnelResponse{Status: http.StatusOK}, make([]byte, 256<<10))
		_ = ws.WriteMessage(websocket.BinaryMessage, reply)
		_, _, _ = ws.ReadMessage()
	}))
	defer srv.Close()
	c := NewClient(srv.URL, ClientOptions{ReadMaxBytes: 1 << 10})
	defer c.Close()
	conn := scorixconnect.Dial(srv.URL, scorixconnect.ConnOptions{HTTPClient: c})
	if _, err := call(t, conn, "Who", ""); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("a reply past the cap = %v", err)
	}
}

func TestAPanicFailsItsCallAloneAndTellsTheClientNothingOfIt(t *testing.T) {
	f := startTunnel(t, TunnelOptions{})
	for _, how := range []string{"handler", "abort"} {
		c := f.conn(t, "/tunnel", ClientOptions{}, nil)
		_, err := call(t, c, "Panic", how)
		if connect.CodeOf(err) != connect.CodeInternal || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: %v, want a bare CodeInternal", how, err)
		}
		if got, err := call(t, c, "Who", "x"); err != nil || got != "ana:x" {
			t.Errorf("after %s: %q, %v", how, got, err)
		}
	}
}

func TestACallMaySetNoHeaderThatAProxyInFrontWouldHaveFiltered(t *testing.T) {
	var user atomic.Value
	watch := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user.Store(r.Header.Get("X-Remote-User") + "/" + r.Header.Get("X-Actor"))
			next.ServeHTTP(w, r)
		})
	}
	f := startTunnel(t, TunnelOptions{Headers: []string{"x-actor"}, Shed: watch})
	for _, name := range []string{"X-Remote-User", "x-remote-user", "X-Forwarded-For", "Cookie"} {
		c := f.conn(t, "/tunnel", ClientOptions{}, func(_ context.Context, h http.Header) { h[name] = []string{"admin"} })
		_, err := call(t, c, "Who", "x")
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), http.CanonicalHeaderKey(name)) {
			t.Errorf("a call setting %s = %v, want CodeInvalidArgument naming it", name, err)
		}
	}
	if got := user.Load(); got != nil {
		t.Fatalf("a refused call reached the handler as %v", got)
	}
	up := http.Header{"Authorization": {"Bearer ana"}, "X-Remote-User": {"ana"}}
	c := f.conn(t, "/tunnel", ClientOptions{Header: up}, func(_ context.Context, h http.Header) {
		h.Set("X-Actor", "bob")
		h.Set("Idempotency-Key", "k")
		h.Set("Traceparent", "00-1-1-00")
	})
	if _, err := call(t, c, "Who", "x"); err != nil || user.Load() != "ana/bob" {
		t.Fatalf("upgrade and named headers: %v, %v", user.Load(), err)
	}
}
