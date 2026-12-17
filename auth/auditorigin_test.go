package auth

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

func TestAnAuditedCallKeepsWhereItCameFromAndWhomItActedOn(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "root"}, strongPassword, []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	bo, err := u.web().login.Accounts().Create(context.Background(), identity.User{Login: "bo"}, strongPassword, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := u.browser(t)
	u.signIn(t, b, "root", strongPassword)
	sess := u.session(t, b)
	r, _ := http.NewRequest("GET", u.ts.URL+"/", nil)
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.Header.Set("User-Agent", "Firefox/1 "+strings.Repeat("x", 400))
	for _, c := range b.Jar.Cookies(r.URL) {
		r.AddCookie(c)
	}
	ctx, _, err := (&Module{a: u.appAuth}).Caller(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.call(ctx, "sys:auth:users:disable", map[string]any{"id": bo.ID}); err != nil {
		t.Fatal(err)
	}
	page, err := u.call(asSession(sess), "sys:auth:audit:list", map[string]any{"procedure": "sys:auth:users:disable", "targetLogin": "bo", "credential": "session:" + sess.Handle()})
	if err != nil {
		t.Fatal(err)
	}
	entries := allowed(page)
	if len(entries) != 1 {
		t.Fatalf("entries = %v", page)
	}
	e := entries[0]
	switch {
	case e["clientIp"] != "203.0.113.9":
		t.Errorf("client ip = %v", e["clientIp"])
	case len(e["userAgent"].(string)) != identity.MaxAuditUserAgent || !strings.HasPrefix(e["userAgent"].(string), "Firefox/1"):
		t.Errorf("user agent = %v", e["userAgent"])
	case e["targetKind"] != identity.AuditTargetUser || e["targetId"] != bo.ID || e["targetLogin"] != "bo":
		t.Errorf("target = %v %v %v", e["targetKind"], e["targetId"], e["targetLogin"])
	}
}

func TestATokenIsAuditedByTheIDItsOwnerSeesNeverByItsText(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	out, err := u.call(root, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil {
		t.Fatal(err)
	}
	token, id := out["token"].(string), out["info"].(map[string]any)["id"].(string)
	got := auditlog.TokenCredential(token)
	if got != "token:"+id || strings.Contains(got, token) {
		t.Fatalf("credential %q for token id %q", got, id)
	}
	r, _ := http.NewRequest("GET", u.ts.URL+"/", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	ctx, _, err := (&Module{a: u.appAuth}).Caller(r)
	if err != nil {
		t.Fatal(err)
	}
	if o := auditlog.OriginFrom(ctx); o.Credential != got {
		t.Fatalf("origin credential = %q, want %q", o.Credential, got)
	}
}

func TestTheAuditSinkGetsEveryStoredRecordAsOneJSONLine(t *testing.T) {
	var buf bytes.Buffer
	log := &auditlog.AuditLog{Store: nopAudit{}, Sink: auditlog.JSONSink(&buf)}
	ctx := auditlog.WithOrigin(context.Background(), auditlog.Origin{ClientIP: "198.51.100.1", Credential: "session:h"})
	log.Record(ctx, kernel.Audit{Procedure: "orders.delete", Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}})
	line := buf.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, `"scorix_audit":`) || !strings.Contains(line, `"client_ip":"198.51.100.1"`) || !strings.Contains(line, `"credential":"session:h"`) {
		t.Fatalf("sink got %q", line)
	}
}

func TestAnUnknownAuditSinkStopsStartupNamingTheVariable(t *testing.T) {
	env := map[string]string{"SCORIX_AUDIT_SINK": "kafka"}
	_, err := webAuthFrom(func(k string) string { return env[k] }, nil)
	if err == nil || !strings.Contains(err.Error(), "SCORIX_AUDIT_SINK") {
		t.Fatalf("err = %v", err)
	}
}

type nopAudit struct{ identity.AuditStore }

func (nopAudit) Append(context.Context, identity.AuditRecord) error { return nil }

func TestTheAuditTargetIsWhatTheCommandDeclaresItActsOn(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	if _, err := u.call(root, "sys:auth:teams:create", map[string]any{"name": "ops"}); err != nil {
		t.Fatal(err)
	}
	page, err := u.call(root, "sys:auth:audit:list", map[string]any{"procedure": "sys:auth:teams:create", "targetKind": "team", "targetId": "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if entries := allowed(page); len(entries) != 1 {
		t.Fatalf("entries = %v", page)
	}
}

func allowed(page map[string]any) []map[string]any {
	var out []map[string]any
	entries, _ := page["entries"].([]any)
	for _, e := range entries {
		if e := e.(map[string]any); e["decision"] == "allow" {
			out = append(out, e)
		}
	}
	return out
}

func TestASuperuserAuditRowNamesItsTargetAndRequestLikeAnyOtherRow(t *testing.T) {
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana", "operator")
	if _, err := u.call(root, "sys:auth:users:revokeSessions", map[string]any{"userId": ana.ID}); err != nil {
		t.Fatal(err)
	}
	rows, _, err := u.web().auditLog.List(context.Background(), identity.AuditQuery{Procedure: "sys:auth:users:revokeSessions", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var super *identity.AuditRecord
	for i := range rows {
		if rows[i].Decision == authz.ReasonSuperuser {
			super = &rows[i]
		}
	}
	if super == nil {
		t.Fatalf("no superuser row among %+v", rows)
	}
	if super.TargetKind != identity.AuditTargetUser || super.TargetID != ana.ID || super.TargetLogin != "ana" || !strings.Contains(super.Request, ana.ID) {
		t.Fatalf("the superuser row lacks its target: %+v", *super)
	}
}
