package auth

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestASocketOpenedWithARevokedTokenClosesWithoutWaitingForAMessage(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	u.admin(t, "root")
	_, asAna := u.person(t, "ana", "admin")
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil {
		t.Fatal(err)
	}
	u.web().socketPoll = 20 * time.Millisecond
	sock, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(u.ts.URL, "http")+"/ipc", http.Header{"Authorization": {"Bearer " + made["token"].(string)}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sock.Close() }()
	info := made["info"].(map[string]any)
	if _, err := u.call(asAna, "sys:auth:tokens:revoke", map[string]any{"id": info["id"]}); err != nil {
		t.Fatal(err)
	}
	_ = sock.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := sock.ReadMessage()
		if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
			if ce.Code != 4401 {
				t.Fatalf("closed with %d", ce.Code)
			}
			return
		}
		if err != nil {
			t.Fatalf("a revoked token left its socket open: %v", err)
		}
	}
}
