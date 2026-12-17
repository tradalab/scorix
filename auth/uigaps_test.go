package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/webview"
)

func reasonOf(err error) any {
	if fe, ok := errors.AsType[*fault.Error](err); ok {
		return fe.Details["reason"]
	}
	return nil
}

func TestAServiceAccountShowsWhoCreatedItInTheUserList(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	bot, err := u.call(root, "sys:auth:users:create", map[string]any{"login": "bot", "kind": "service"})
	if err != nil {
		t.Fatal(err)
	}
	me, err := u.call(root, "sys:auth:users:get", map[string]any{"login": "root"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := u.call(root, "sys:auth:users:get", map[string]any{"id": bot["id"]})
	if err != nil || got["ownerId"] != me["id"] || got["ownerLogin"] != "root" {
		t.Fatalf("users:get owner = %v %v, %v", got["ownerId"], got["ownerLogin"], err)
	}
	list, err := u.call(root, "sys:auth:users:list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range list["users"].([]any) {
		row := x.(map[string]any)
		want := map[string]string{"bot": "root", "root": ""}[row["login"].(string)]
		if row["ownerLogin"] != want {
			t.Errorf("users:list %s owner = %v, want %q", row["login"], row["ownerLogin"], want)
		}
	}
}

func TestLastAdminAndSelfRefusalsCarryAReasonCode(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	me, err := u.call(root, "sys:auth:users:get", map[string]any{"login": "root"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = u.call(root, "sys:auth:users:disable", map[string]any{"id": me["id"]})
	if fault.CodeOf(err) != fault.CodeFailedPrecondition || reasonOf(err) != ReasonSelf {
		t.Fatalf("disabling yourself = %v, reason %v; want %q", err, reasonOf(err), ReasonSelf)
	}
	ana, asAna := u.person(t, "ana", "admin")
	if _, err := u.call(asAna, "sys:auth:users:disable", map[string]any{"id": me["id"]}); err != nil {
		t.Fatal(err)
	}
	_, err = u.call(asAna, "sys:auth:users:update", map[string]any{"id": ana.ID, "roles": map[string]any{"roles": []string{}}})
	if fault.CodeOf(err) != fault.CodeFailedPrecondition || reasonOf(err) != ReasonLastAdmin {
		t.Fatalf("demoting the last admin = %v, reason %v; want %q", err, reasonOf(err), ReasonLastAdmin)
	}
}

func TestAPendingAccountIsFlaggedUntilAnAdminEnablesIt(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	dir := u.web().dir
	waiting := identity.User{ID: identity.NewID(), Login: "ana", Kind: identity.Person, Source: "oidc:https://idp.example", Disabled: true, Pending: true, Stamp: "s", Created: time.Now(), Updated: time.Now()}
	if err := dir.Create(context.Background(), waiting); err != nil {
		t.Fatal(err)
	}
	got, err := u.call(root, "sys:auth:users:get", map[string]any{"id": waiting.ID})
	if err != nil || got["pending"] != true {
		t.Fatalf("users:get pending = %v %v, want true", got["pending"], err)
	}
	enabled, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": waiting.ID, "disabled": false})
	if err != nil || enabled["pending"] != false {
		t.Fatalf("enabled pending = %v %v, want false", enabled["pending"], err)
	}
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": waiting.ID}); err != nil {
		t.Fatal(err)
	}
	if again, _ := u.call(root, "sys:auth:users:get", map[string]any{"id": waiting.ID}); again["pending"] != false {
		t.Fatalf("disabling an approved account made it pending again: %v", again["pending"])
	}
}

func TestTheTokenPolicyReportsTheServersMaxDays(t *testing.T) {
	for env, want := range map[string]float64{"": 365, "30": 30, "0": 0} {
		t.Run("max="+env, func(t *testing.T) {
			t.Setenv("SCORIX_TOKEN_MAX_DAYS", env)
			u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
			asAna := u.admin(t, "ana")
			got, err := u.call(asAna, "sys:auth:tokens:policy", map[string]any{})
			if err != nil || got["maxDays"] != want {
				t.Fatalf("tokens:policy = %v %v, want maxDays %v", got, err, want)
			}
		})
	}
}

func TestUnreadCountsTheCallersOwnUnreadNotices(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ana, asAna := u.person(t, "ana")
	st := u.web().stores.Notices
	for _, id := range []string{"n1", "n2"} {
		if _, err := st.AddNotice(context.Background(), identity.Notice{ID: id, UserID: ana.ID, Kind: identity.NoticeNewIP, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := u.call(asAna, "sys:auth:notices:read", map[string]any{"ids": []string{"n1"}}); err != nil {
		t.Fatal(err)
	}
	got, err := u.call(asAna, "sys:auth:notices:unread", nil)
	if err != nil || got["count"] != float64(1) {
		t.Fatalf("notices:unread = %v %v, want 1", got, err)
	}
}

func TestANewNoticeIsPushedToItsUsersSockets(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ana, asAna := u.person(t, "ana", "admin")
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil {
		t.Fatal(err)
	}
	sock, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(u.ts.URL, "http")+"/ipc", http.Header{"Authorization": {"Bearer " + made["token"].(string)}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sock.Close() }()
	_ = sock.SetReadDeadline(time.Now().Add(5 * time.Second))
	wsSend(t, sock, webview.Message{ID: "1", Kind: "command", Name: "sys:auth:me", State: "start"})
	for m := wsRecv(t, sock); m.ID != "1"; m = wsRecv(t, sock) {
	}
	if _, err := u.web().stores.Notices.AddNotice(context.Background(), identity.Notice{ID: "n-push", UserID: ana.ID, Kind: identity.NoticeNewIP, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for {
		m := wsRecv(t, sock)
		if m.Name != NoticeEvent {
			continue
		}
		var data map[string]string
		_ = json.Unmarshal(m.Data, &data)
		if data["id"] == "n-push" {
			if data["kind"] != identity.NoticeNewIP {
				t.Fatalf("event data %v", data)
			}
			return
		}
	}
}
