package app

import (
	"context"
	"encoding/json"
	"testing"
	"testing/fstest"

	"github.com/tradalab/scorix/internal/driver/headless"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

func TestAListingOverADuplexStreamIsFilteredAfterTheRead(t *testing.T) {
	withHeadlessDriver(t)
	a := desktop(t, docPolicy{allowed: map[string]bool{"a": true, "c": true}})
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	RegisterDuplex(a, "doc:chat", func(_ context.Context, s *Stream[struct{}, docs]) error {
		return s.Send(&docs{Docs: []doc{{"a"}, {"b"}, {"c"}}})
	})
	a.Rule("doc:chat", kernel.Rule{Permission: "doc.read", ResourceList: "doc", Effect: kernel.EffectReadonly})
	ready := make(chan struct{})
	a.OnReady(func(*App) { close(ready) })
	done := make(chan error, 1)
	go func() { done <- a.Run() }()
	<-ready
	defer func() {
		a.Quit()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	w := a.MainWindow().Window
	open, _ := json.Marshal(webview.Message{ID: "d", Kind: webview.KindRPC, Name: "doc:chat", State: webview.StateOpen})
	headless.Inject(w, open)
	end, _ := json.Marshal(webview.Message{ID: "d", Kind: webview.KindRPC, Name: "doc:chat", State: webview.StateEnd})
	headless.Inject(w, end)
	if r := waitReply(t, w, "d"); r.State != webview.StateDone {
		t.Fatalf("the call ended %s %q", r.State, r.Error)
	}
	var frames []string
	for _, raw := range headless.Sent(w) {
		var m webview.Message
		if json.Unmarshal(raw, &m) == nil && m.ID == "d" && m.State == webview.StateMsg {
			frames = append(frames, string(m.Data))
		}
	}
	if len(frames) != 1 || frames[0] != `{"docs":[{"id":"a"},{"id":"c"}]}` {
		t.Fatalf("frames %v", frames)
	}
}
