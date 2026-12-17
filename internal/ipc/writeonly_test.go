package ipc_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

func account() *redactpb.Account {
	pin := "1234"
	return &redactpb.Account{
		Id: "a1", Name: "ops", Password: "hunter2", Pin: &pin,
		Owner:   &redactpb.Owner{Team: "core", Token: "owner-token"},
		Members: []*redactpb.Owner{{Team: "edge", Token: "member-token"}, {Team: "none"}},
		ByTeam:  map[string]*redactpb.Owner{"core": {Team: "core", Token: "map-token"}},
	}
}

func dispatch(t *testing.T, reg *ipc.Registry, via kernel.Via, msg webview.Message) webview.Message {
	t.Helper()
	var mu sync.Mutex
	var out [][]byte
	d := ipc.NewDispatcher(reg, func(b []byte) error {
		mu.Lock()
		out = append(out, b)
		mu.Unlock()
		return nil
	})
	d.BindContext(kernel.WithVia(context.Background(), via))
	raw, _ := json.Marshal(msg)
	d.Handle(raw)
	defer func() { _ = d.Close(context.Background()) }()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		mu.Lock()
		for _, b := range out {
			var m webview.Message
			_ = json.Unmarshal(b, &m)
			if m.State == "done" && len(m.Data) > 0 || m.State == webview.StateMsg {
				mu.Unlock()
				return m
			}
		}
		mu.Unlock()
	}
	t.Fatalf("no reply in %q", out)
	return webview.Message{}
}

func accountRegistry() *ipc.Registry {
	reg := ipc.NewRegistry()
	reg.Command("account", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return account(), nil })
	reg.RPC("accounts", ipc.ServerStream, func(ctx context.Context, s ipc.RawStream) error { return s.Send(account()) })
	return reg
}

func TestTheShellLearnsAWriteOnlyFieldIsSetWithoutItsValue(t *testing.T) {
	reply := dispatch(t, accountRegistry(), kernel.ViaIPC, webview.Message{ID: "1", Kind: "command", Name: "account", State: "start"})
	if s := string(reply.Data); strings.Contains(s, "hunter2") || strings.Contains(s, "token\"") || strings.Contains(s, "1234") {
		t.Fatalf("a write_only value reached the shell: %s", s)
	}
	var got struct {
		ID          string `json:"id"`
		PasswordSet bool   `json:"passwordSet"`
		PinSet      bool   `json:"pinSet"`
		KeySet      *bool  `json:"private_keySet"`
		Owner       struct {
			TokenSet bool `json:"tokenSet"`
		} `json:"owner"`
		Members []struct {
			Team     string `json:"team"`
			TokenSet *bool  `json:"tokenSet"`
		} `json:"members"`
		ByTeam map[string]struct {
			TokenSet bool `json:"tokenSet"`
		} `json:"by_team"`
	}
	if err := json.Unmarshal(reply.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "a1" || !got.PasswordSet || !got.PinSet || !got.Owner.TokenSet || !got.ByTeam["core"].TokenSet {
		t.Fatalf("the shell was not told which write_only fields are set: %s", reply.Data)
	}
	if len(got.Members) != 2 || got.Members[0].TokenSet == nil || got.Members[1].TokenSet != nil || got.KeySet != nil {
		t.Fatalf("a field with no value was flagged set, or a set one was not: %s", reply.Data)
	}
}

func TestAWriteOnlyFieldNeverLeavesTheServer(t *testing.T) {
	reg := accountRegistry()
	for _, via := range []kernel.Via{kernel.ViaIPC, kernel.ViaWebSocket} {
		reply := dispatch(t, reg, via, webview.Message{ID: "2", Kind: webview.KindRPC, Name: "accounts", State: webview.StateOpen, Data: json.RawMessage(`{}`)})
		if s := string(reply.Data); strings.Contains(s, "hunter2") || strings.Contains(s, "member-token") || !strings.Contains(s, `"passwordSet":true`) {
			t.Fatalf("%s stream frame: %s", via, s)
		}
	}
	res, err := reg.Invoke(context.Background(), "account", nil)
	if err != nil || strings.Contains(string(res), "hunter2") {
		t.Fatalf("Invoke = %s, %v", res, err)
	}
	var sent []any
	if _, err := reg.InvokeStream(context.Background(), "accounts", nil, func(v any) error { sent = append(sent, v); return nil }); err != nil {
		t.Fatal(err)
	}
	if a, _ := sent[0].(*redactpb.Account); a == nil || a.Password != "" {
		t.Fatalf("InvokeStream sent %v", sent)
	}
}

func TestRevealSecretsLetsWriteOnlyFieldsReachOnlyTheDesktopWindow(t *testing.T) {
	reg := accountRegistry()
	reg.SetRevealSecrets(true)
	msg := webview.Message{ID: "3", Kind: "command", Name: "account", State: "start"}
	if s := string(dispatch(t, reg, kernel.ViaIPC, msg).Data); !strings.Contains(s, "hunter2") {
		t.Fatalf("reveal_secrets still cleared the window's reply: %s", s)
	}
	if s := string(dispatch(t, reg, kernel.ViaWebSocket, msg).Data); strings.Contains(s, "hunter2") {
		t.Fatalf("reveal_secrets let a write_only value reach a socket: %s", s)
	}
}

type desktopKey struct {
	Id     string `json:"id"`
	ApiKey string `json:"api_key"`
}

func (desktopKey) WriteOnlyFields() []string {
	return []string{"api_key"}
}

type desktopKeys struct {
	Keys  []*desktopKey         `json:"keys"`
	ByEnv map[string]desktopKey `json:"by_env"`
}

func desktopRegistry() *ipc.Registry {
	reg := ipc.NewRegistry()
	reg.Command("key", func(context.Context, json.RawMessage, ipc.Stream) (any, error) {
		return desktopKey{Id: "k1", ApiKey: "sk-live"}, nil
	})
	reg.Command("keys", func(context.Context, json.RawMessage, ipc.Stream) (any, error) {
		return &desktopKeys{Keys: []*desktopKey{{Id: "k1", ApiKey: "sk-live"}, {Id: "k2"}}, ByEnv: map[string]desktopKey{"prod": {Id: "k3", ApiKey: "sk-prod"}}}, nil
	})
	reg.RPC("keyStream", ipc.ServerStream, func(ctx context.Context, s ipc.RawStream) error {
		return s.Send(desktopKey{Id: "k1", ApiKey: "sk-live"})
	})
	return reg
}

func TestADesktopHandlerNeverSendsAWriteOnlyValue(t *testing.T) {
	reg := desktopRegistry()
	for _, via := range []kernel.Via{kernel.ViaIPC, kernel.ViaWebSocket} {
		one := string(dispatch(t, reg, via, webview.Message{ID: "1", Kind: "command", Name: "key", State: "start"}).Data)
		if one != `{"api_keySet":true,"id":"k1"}` {
			t.Fatalf("%s key: %s", via, one)
		}
		list := string(dispatch(t, reg, via, webview.Message{ID: "2", Kind: "command", Name: "keys", State: "start"}).Data)
		if list != `{"by_env":{"prod":{"api_keySet":true,"id":"k3"}},"keys":[{"api_keySet":true,"id":"k1"},{"id":"k2"}]}` {
			t.Fatalf("%s keys: %s", via, list)
		}
		frame := string(dispatch(t, reg, via, webview.Message{ID: "3", Kind: webview.KindRPC, Name: "keyStream", State: webview.StateOpen, Data: json.RawMessage(`{}`)}).Data)
		if strings.Contains(frame, "sk-live") || !strings.Contains(frame, `"api_keySet":true`) {
			t.Fatalf("%s stream frame: %s", via, frame)
		}
	}
	var sent []byte
	if _, err := reg.InvokeStream(context.Background(), "keyStream", nil, func(v any) error {
		var err error
		sent, err = json.Marshal(v)
		return err
	}); err != nil || string(sent) != `{"id":"k1"}` {
		t.Fatalf("InvokeStream sent %s, %v", sent, err)
	}
	if saved, _ := json.Marshal(desktopKey{Id: "k1", ApiKey: "sk-live"}); !strings.Contains(string(saved), "sk-live") {
		t.Fatalf("the type lost its write_only value outside IPC: %s", saved)
	}
}

func TestRevealSecretsLetsADesktopTypesWriteOnlyValueReachOnlyTheWindow(t *testing.T) {
	reg := desktopRegistry()
	reg.SetRevealSecrets(true)
	msg := webview.Message{ID: "4", Kind: "command", Name: "key", State: "start"}
	if s := string(dispatch(t, reg, kernel.ViaIPC, msg).Data); !strings.Contains(s, "sk-live") {
		t.Fatalf("reveal_secrets still cleared the window's reply: %s", s)
	}
	if s := string(dispatch(t, reg, kernel.ViaWebSocket, msg).Data); strings.Contains(s, "sk-live") {
		t.Fatalf("reveal_secrets let a write_only value reach a socket: %s", s)
	}
}

type sshGo struct {
	Host     string `json:"host"`
	Password string `json:"password"`
}

func (sshGo) WriteOnlyFields() []string { return []string{"password"} }

type ConnGo struct {
	ID  string `json:"id"`
	SSH sshGo  `json:"ssh"`
}

type KeyGo struct {
	Key string `json:"key"`
}

func (KeyGo) WriteOnlyFields() []string { return []string{"key"} }

type connHidden struct {
	ConnGo
	Pin string `json:"pin"`
}

func (connHidden) WriteOnlyFields() []string { return []string{"pin"} }

func TestAWriteOnlyFieldOfAnEmbeddedStructNeverLeaves(t *testing.T) {
	conn := ConnGo{ID: "1", SSH: sshGo{Host: "h", Password: "hunter2"}}
	for name, v := range map[string]any{
		"nested in an embedded struct": struct {
			ConnGo
			Status string `json:"status"`
		}{conn, "up"},
		"nested in an embedded pointer": struct{ *ConnGo }{&conn},
		"two embedded hiders": struct {
			KeyGo
			sshGo
		}{KeyGo{"hunter2"}, conn.SSH},
		"an unexported embedded struct": struct{ connHidden }{connHidden{conn, "hunter2"}},
		"a nil embedded pointer":        struct{ *KeyGo }{},
	} {
		reg := ipc.NewRegistry()
		reg.Command("conn", func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return v, nil })
		reply := dispatch(t, reg, kernel.ViaIPC, webview.Message{ID: "1", Kind: "command", Name: "conn", State: "start"})
		if strings.Contains(string(reply.Data), "hunter2") {
			t.Errorf("%s reached the shell: %s", name, reply.Data)
		}
	}
}
