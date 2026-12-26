package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
	"github.com/tradalab/scorix/transport/ws"
)

type blocking struct {
	http.Handler
	background bool
}

func (b blocking) Background(*http.Request) bool { return b.background }

func TestBackgroundCallsLeaveTheLastPlacesToTheRest(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	wait := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { entered <- struct{}{}; <-release })
	s := New(Options{MaxInFlight: 4})
	s.Mount("/work", blocking{wait, false})
	s.Mount("/sweep", blocking{wait, true})
	h := s.handler()
	try := func(path string) int {
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { h.ServeHTTP(rec, httptest.NewRequest("POST", path, nil)); close(done) }()
		select {
		case <-entered:
			return http.StatusOK
		case <-done:
			return rec.Code
		}
	}
	defer close(release)
	for i := range 3 {
		if code := try("/sweep"); code != http.StatusOK {
			t.Fatalf("background call %d on an idle server = %d", i, code)
		}
	}
	if code := try("/sweep"); code != http.StatusServiceUnavailable {
		t.Errorf("a background call took the last place: %d", code)
	}
	if code := try("/work"); code != http.StatusOK {
		t.Errorf("a call someone waits for = %d, want the last place", code)
	}
}

func TestBackgroundCallsStopWhileTheCPUIsHotAndTheRestGoOn(t *testing.T) {
	busy := 0.5
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	s := New(Options{ShedAboveCPU: 0.8})
	s.load.cpu = func() float64 { return busy }
	s.cpuOn.Store(true)
	s.Mount("/work", blocking{ok, false})
	s.Mount("/sweep", blocking{ok, true})
	code := func(path string) int {
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, httptest.NewRequest("POST", path, nil))
		return rec.Code
	}
	if c := code("/sweep"); c != http.StatusOK {
		t.Errorf("a cool server refused background work: %d", c)
	}
	busy = 0.9
	if work, sweep := code("/work"), code("/sweep"); work != http.StatusOK || sweep != http.StatusServiceUnavailable {
		t.Errorf("hot: work %d, background %d, want 200 and 503", work, sweep)
	}
}

func TestAConnectMuxTellsTheServerWhichRPCsAreBackground(t *testing.T) {
	m, err := scorixconnect.NewMux(scorixconnect.Options{Auth: anyone, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	same := func(_ context.Context, in *wrapperspb.StringValue) (*wrapperspb.StringValue, error) { return in, nil }
	scorixconnect.Unary(m, "/t.S/Sweep", kernel.Rule{Background: true}, same)
	scorixconnect.Unary(m, "/t.S/Get", kernel.Rule{}, same)
	s := New(Options{ShedAboveCPU: 0.8})
	s.load.cpu = func() float64 { return 1 }
	s.cpuOn.Store(true)
	s.Mount("/t.S/", m)
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	conn := scorixconnect.Dial(srv.URL, scorixconnect.ConnOptions{})
	for name, want := range map[string]connect.Code{"/t.S/Sweep": connect.CodeUnavailable, "/t.S/Get": 0} {
		_, err := scorixconnect.Call[wrapperspb.StringValue, wrapperspb.StringValue](t.Context(), conn, name, wrapperspb.String("x"))
		if (err == nil) != (want == 0) || (err != nil && connect.CodeOf(err) != want) {
			t.Errorf("%s = %v, want code %v", name, err, want)
		}
	}
}

func TestAWebSocketUpgradesBehindTheAccessLog(t *testing.T) {
	m, err := scorixconnect.NewMux(scorixconnect.Options{Auth: anyone, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	scorixconnect.ServerStream(m, "/t.S/Watch", kernel.Rule{}, func(_ context.Context, in *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
		return send(in)
	})
	sockets, err := ws.New(ws.Options{Mux: m})
	if err != nil {
		t.Fatal(err)
	}
	var log safeBuffer
	s := New(Options{Log: slog.New(slog.NewJSONHandler(&log, nil)), MaxInFlight: 1})
	s.Stream("/ws/", http.StripPrefix("/ws", sockets), StreamOptions{MaxConns: 2})
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/t.S/Watch", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"message":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := c.ReadMessage(); err != nil || string(raw) != `{"message":"hi"}` {
		t.Fatalf("frame = %s, %v", raw, err)
	}
	for err == nil {
		_, _, err = c.ReadMessage()
	}
	for until := time.Now().Add(3 * time.Second); !strings.Contains(log.String(), `"status":101`); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("access line = %s, want status 101", log.String())
		}
	}
}
