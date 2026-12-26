package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

func TestACommandOverItsInFlightCapIsRefusedUntilTheRunningOneEnds(t *testing.T) {
	a, _ := ruledApp(t, Options{})
	started, finish := make(chan struct{}, 1), make(chan struct{})
	a.Command("jobs:run", func(context.Context, json.RawMessage, ipc.Stream) (any, error) {
		started <- struct{}{}
		<-finish
		return "ran", nil
	})
	a.Rule("jobs:run", kernel.Rule{Effect: kernel.EffectReadonly, Caps: []kernel.Cap{{Calls: 1, Per: kernel.PerCaller}}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	c := dialWS(t, ts)
	t.Cleanup(func() { _ = c.Close() })
	start := func(id string) {
		wsSend(t, c, webview.Message{ID: id, Kind: "command", Name: "jobs:run", State: "start"})
	}
	start("1")
	<-started
	start("2")
	if m := wsRecv(t, c); m.ID != "2" || m.State != "error" {
		t.Errorf("a second call while the first runs = %+v, want it refused", m)
	}
	close(finish)
	if m := wsRecv(t, c); m.ID != "1" || m.State != "done" {
		t.Errorf("the running call = %+v", m)
	}
	start("3")
	if m := wsRecv(t, c); m.ID != "3" || m.State != "done" {
		t.Errorf("a call after the first ended = %+v", m)
	}
}
