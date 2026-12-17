package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/webview"
)

type countedSessions struct {
	*memory.Sessions
	gets atomic.Int64
}

func (c *countedSessions) Get(ctx context.Context, id [32]byte) (identity.Session, error) {
	c.gets.Add(1)
	return c.Sessions.Get(ctx, id)
}

func TestASocketRechecksItsSessionAtMostOnceEveryThirtySecondsYetARevocationStillClosesIt(t *testing.T) {
	a, err := newApp(app.Options{URL: "scorix://app/index.html", WebToken: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	store := &countedSessions{Sessions: memory.NewSessions()}
	var mu sync.Mutex
	clock := time.Now()
	sessions := a.web().sessions
	sessions.Store = store
	sessions.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html><head></head><body>hi</body></html>")}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	noFollow := ts.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := noFollow.Get(ts.URL + "/?token=s3cret")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	var cookie, secret string
	for _, c := range res.Cookies() {
		if c.Name == web.NewCookies("scorix").Session(false) {
			cookie, secret = c.Name+"="+c.Value, c.Value
		}
	}
	tab, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ipc", http.Header{"Cookie": {cookie}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tab.Close() }()
	roundTrip := func(id string) {
		wsSend(t, tab, webview.Message{ID: id, Kind: "command", Name: "sys:auth:sessions", State: "start"})
		if m := wsRecv(t, tab); m.State != "done" {
			t.Fatalf("command %s: %+v", id, m)
		}
	}
	roundTrip("0")
	before := store.gets.Load()
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		roundTrip(id)
	}
	if n := store.gets.Load() - before; n != 0 {
		t.Fatalf("five messages within thirty seconds read the session %d times", n)
	}
	mu.Lock()
	clock = clock.Add(socketRecheckEvery)
	mu.Unlock()
	roundTrip("6")
	roundTrip("7")
	if n := store.gets.Load() - before; n != 1 {
		t.Fatalf("two messages after thirty seconds read the session %d times", n)
	}
	sess, err := sessions.Get(context.Background(), secret)
	if err != nil {
		t.Fatal(err)
	}
	if ended, err := sessions.End(context.Background(), sess.Principal, sess.Handle()); !ended || err != nil {
		t.Fatalf("end: %v %v", ended, err)
	}
	_ = tab.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := tab.ReadMessage()
		if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
			if ce.Code != 4401 {
				t.Fatalf("closed with %d", ce.Code)
			}
			return
		}
		if err != nil {
			t.Fatalf("a revoked session left its socket open: %v", err)
		}
	}
}
