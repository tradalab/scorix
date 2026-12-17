package auth

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/kernel"
)

func noticeKinds(t *testing.T, u userApp, ctx context.Context) map[string]int {
	t.Helper()
	out, err := u.call(ctx, "sys:auth:notices:list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, n := range out["notices"].([]any) {
		n := n.(map[string]any)
		kind := n["kind"].(string)
		if data, ok := n["data"].(map[string]any); ok && data["change"] != nil {
			kind += ":" + data["change"].(string)
		}
		kinds[kind]++
	}
	return kinds
}

func waitNotice(t *testing.T, u userApp, ctx context.Context, kind string) map[string]int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		kinds := noticeKinds(t, u, ctx)
		if kinds[kind] > 0 || time.Now().After(deadline) {
			return kinds
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestANewTokenLeavesAnInAppNoticeWhenTheAppSendsNoMail(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ana := u.admin(t, "ana")
	if _, err := u.call(ana, "sys:auth:tokens:create", map[string]any{"name": "ci"}); err != nil {
		t.Fatal(err)
	}
	if kinds := waitNotice(t, u, ana, "credential:token"); kinds["credential:token"] != 1 {
		t.Fatalf("notices %v", kinds)
	}
	out, err := u.call(ana, "sys:auth:notices:read", map[string]any{"all": true})
	if err != nil || out["read"].(float64) < 1 {
		t.Fatalf("read %v %v", out, err)
	}
	if unread, _ := u.call(ana, "sys:auth:notices:list", map[string]any{"unread": true}); len(unread["notices"].([]any)) != 0 {
		t.Fatalf("still unread: %v", unread)
	}
}

func TestASignInFromANewAddressAfterFailuresLeavesBothNotices(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	usr, ana := u.person(t, "ana")
	log := u.web().auditLog
	ctx := context.Background()
	at := time.Now()
	for i, e := range []identity.Event{
		{Type: identity.EventSignInSucceeded, User: usr.ID, Data: map[string]any{"ip": "198.51.100.1"}},
		{Type: identity.EventSignInFailed, User: usr.ID, Data: map[string]any{"ip": "203.0.113.9"}},
		{Type: identity.EventSignInFailed, User: usr.ID, Data: map[string]any{"ip": "203.0.113.9"}},
	} {
		e.At = at.Add(time.Duration(i+1) * time.Minute)
		log.RecordEvent(ctx, e)
	}
	u.signInNotices(ctx, identity.Event{Type: identity.EventSignInSucceeded, User: usr.ID, Data: map[string]any{"ip": "203.0.113.9", "amr": []string{"pwd"}}})
	kinds := noticeKinds(t, u, ana)
	if kinds[identity.NoticeNewIP] != 1 || kinds[identity.NoticeFailures] != 1 {
		t.Fatalf("notices %v", kinds)
	}
	u.signInNotices(ctx, identity.Event{Type: identity.EventSignInSucceeded, User: usr.ID, Data: map[string]any{"ip": "198.51.100.1", "amr": []string{"pwd"}}})
	if again := noticeKinds(t, u, ana); again[identity.NoticeNewIP] != 1 {
		t.Fatalf("a known address raised a notice: %v", again)
	}
}

func TestTheFirstAdminSigningInWithoutASecondFactorIsAskedOnceToEnrol(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	if kinds := waitNotice(t, u, root, identity.NoticeMFASuggested); kinds[identity.NoticeMFASuggested] != 1 {
		t.Fatalf("notices %v", kinds)
	}
	u.signIn(t, u.browser(t), "root", strongPassword)
	time.Sleep(200 * time.Millisecond)
	if kinds := noticeKinds(t, u, root); kinds[identity.NoticeMFASuggested] != 1 {
		t.Fatalf("asked again: %v", kinds)
	}
	_, ana := u.person(t, "ana")
	time.Sleep(200 * time.Millisecond)
	if kinds := noticeKinds(t, u, ana); kinds[identity.NoticeMFASuggested] != 0 {
		t.Fatalf("a non-admin was asked: %v", kinds)
	}
}

func TestAnAccountOrTokenAboutToExpireRaisesOneNotice(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ana := u.admin(t, "ana")
	usr, _ := u.web().dir.ByLogin(context.Background(), "ana")
	now := time.Now()
	soon := now.Add(3 * 24 * time.Hour)
	usr, _ = u.web().dir.Get(context.Background(), usr.ID)
	usr.ExpiresAt = &soon
	if err := u.web().dir.Update(context.Background(), usr); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ana, "sys:auth:tokens:create", map[string]any{"name": "ci", "expires": soon.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ana, "sys:auth:tokens:create", map[string]any{"name": "later", "expires": now.Add(30 * 24 * time.Hour).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := u.warnExpiryOnce(context.Background(), now); err != nil {
			t.Fatal(err)
		}
	}
	if kinds := noticeKinds(t, u, ana); kinds[identity.NoticeExpiry] != 2 {
		t.Fatalf("notices %v, want one for the account and one for the token due soon", kinds)
	}
}

func TestLogoutEverywhereEndsEverySessionButTheCurrentWhenAsked(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	_, _ = u.person(t, "ana")
	b1, b2, b3 := u.browser(t), u.browser(t), u.browser(t)
	u.signIn(t, b1, "ana", strongPassword)
	u.signIn(t, b2, "ana", strongPassword)
	u.signIn(t, b3, "ana", strongPassword)
	current := u.session(t, b1)
	p := kernel.Principal{Kind: kernel.User, ID: current.Principal.ID}
	out, err := u.call(asSession(current), "sys:auth:sessions:endAll", map[string]any{"keepCurrent": true})
	if err != nil {
		t.Fatal(err)
	}
	live, _ := u.web().sessions.Of(context.Background(), p)
	if len(live) != 1 || live[0].Handle() != current.Handle() || out["ended"] != float64(3) {
		t.Fatalf("ended %v, live %d", out["ended"], len(live))
	}
	if _, err := u.call(asSession(current), "sys:auth:sessions:endAll", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if live, _ := u.web().sessions.Of(context.Background(), p); len(live) != 0 {
		t.Fatalf("%d sessions outlived logout everywhere", len(live))
	}
}

func TestTheFirstSignInAfterFailuresSinceTheAccountWasMadeLeavesAFailuresNotice(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ctx := context.Background()
	usr, err := u.web().login.Accounts().Create(ctx, identity.User{Login: "ana"}, strongPassword, []string{"operator"})
	if err != nil {
		t.Fatal(err)
	}
	log := u.web().auditLog
	for _, at := range []time.Time{usr.Created.Add(-time.Hour), time.Now().Add(time.Minute), time.Now().Add(2 * time.Minute)} {
		log.RecordEvent(ctx, identity.Event{Type: identity.EventSignInFailed, User: usr.ID, At: at, Data: map[string]any{"ip": "203.0.113.9"}})
	}
	u.signInNotices(ctx, identity.Event{Type: identity.EventSignInSucceeded, User: usr.ID, Data: map[string]any{"ip": "203.0.113.9", "amr": []string{"pwd"}}})
	got, _, err := u.web().stores.Notices.Notices(ctx, identity.NoticeQuery{UserID: usr.ID})
	if err != nil {
		t.Fatal(err)
	}
	var counts []string
	for _, n := range got {
		if n.Kind == identity.NoticeFailures {
			counts = append(counts, n.Data["count"])
		}
	}
	if len(counts) != 1 || counts[0] != "2" {
		t.Fatalf("failures notices %v, want one counting the 2 failures since the account was made", counts)
	}
}

func TestDeletingAUserDeletesTheirNoticesInTheSameUnit(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ctx := context.Background()
	acc := u.web().login.Accounts()
	st := u.web().stores.Notices
	for _, login := range []string{"ana", "idp"} {
		usr, err := acc.Create(ctx, identity.User{Login: login}, strongPassword, []string{"operator"})
		if err != nil {
			t.Fatal(err)
		}
		if login == "idp" {
			if err := acc.Directory.Link(ctx, usr.ID, "oidc:https://corp.example", "sub-1"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.AddNotice(ctx, identity.Notice{ID: identity.NewID(), UserID: usr.ID, Kind: identity.NoticeNewIP, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := u.call(root, "sys:auth:users:delete", map[string]any{"id": usr.ID}); err != nil {
			t.Fatalf("delete %s: %v", login, err)
		}
		if left, _, err := st.Notices(ctx, identity.NoticeQuery{UserID: usr.ID}); err != nil || len(left) != 0 {
			t.Fatalf("notices of the deleted %s are left: %v %v", login, left, err)
		}
	}
	if _, err := acc.Directory.Tombstone(ctx, "oidc:https://corp.example", "sub-1"); err != nil {
		t.Fatalf("the IdP-linked user left no tombstone: %v", err)
	}
}

func TestAFloodOfFailuresStillLeavesTheNewAddressNotice(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	usr, ana := u.person(t, "ana")
	ctx, at := context.Background(), time.Now()
	store := u.web().auditLog.Store
	for i := range identity.MaxListLimit + 1 {
		r := identity.AuditRecord{ID: identity.NewID(), At: at.Add(time.Duration(i+1) * time.Second), ActorKind: string(kernel.User), ActorID: usr.ID,
			Procedure: auditlog.AuditSignIn, Decision: identity.DecisionDeny, ClientIP: "203.0.113.9"}
		if i == 0 {
			r.Decision, r.ClientIP = identity.DecisionAllow, "198.51.100.1"
		}
		if err := store.Append(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	u.signInNotices(ctx, identity.Event{Type: identity.EventSignInSucceeded, User: usr.ID, Data: map[string]any{"ip": "203.0.113.9", "amr": []string{"pwd"}}})
	if kinds := noticeKinds(t, u, ana); kinds[identity.NoticeNewIP] != 1 || kinds[identity.NoticeFailures] != 1 {
		t.Fatalf("notices %v, want one for the failures and one for the new address", kinds)
	}
}

func TestOldNoticesAreSweptEvenWhenExpiryNoticesAreOff(t *testing.T) {
	masterKey(t)
	t.Setenv("SCORIX_WEB_EXPIRY_NOTICE_DAYS", "0")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	usr, _ := u.person(t, "ana")
	ctx, now, st := context.Background(), time.Now(), u.web().stores.Notices
	old := identity.Notice{ID: identity.NewID(), UserID: usr.ID, Kind: identity.NoticeNewIP, Created: now.Add(-identity.NoticeRetention - time.Hour)}
	if _, err := st.AddNotice(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := u.warnExpiryOnce(ctx, now); err != nil {
		t.Fatal(err)
	}
	left, _, err := st.Notices(ctx, identity.NoticeQuery{UserID: usr.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range left {
		if n.ID == old.ID {
			t.Fatal("a notice past the retention is still there")
		}
	}
}
