package app

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

func TestACommandOverItsRateIsRefusedInTheApp(t *testing.T) {
	a, _ := ruledApp(t, Options{})
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly, Rates: []kernel.Rate{{Calls: 1, Window: time.Minute, Per: kernel.PerAddress}}})
	ts := httptest.NewServer(a.Handler())
	defer ts.Close()
	c := dialWS(t, ts)
	t.Cleanup(func() { _ = c.Close() })
	wsSend(t, c, webview.Message{ID: "1", Kind: "command", Name: "keys:get", State: "start"})
	if m := wsRecv(t, c); m.State != "done" {
		t.Fatalf("the first call = %+v", m)
	}
	wsSend(t, c, webview.Message{ID: "2", Kind: "command", Name: "keys:get", State: "start"})
	if m := wsRecv(t, c); m.State != "error" {
		t.Errorf("the second call = %+v, want it refused", m)
	}
}
