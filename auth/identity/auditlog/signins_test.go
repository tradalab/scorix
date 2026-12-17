package auditlog_test

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

func TestEverySignInAttemptIsAuditedWithItsAddressAndBrowser(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	log := &auditlog.AuditLog{Store: memory.NewAudit(), Now: func() time.Time { return at }}
	for i, e := range []identity.Event{
		{Type: identity.EventSignInFailed, User: "ana", Data: map[string]any{"ip": "203.0.113.7", "user_agent": "curl/8", "login": "ana"}},
		{Type: identity.EventSignInThrottled, User: "ana", Data: map[string]any{"ip": "203.0.113.7", "wait_s": 4}},
		{Type: identity.EventSignInSucceeded, User: "ana", Actor: kernel.Principal{Kind: kernel.User, ID: "ana"}, Data: map[string]any{"ip": "198.51.100.2", "user_agent": "Firefox", "amr": []string{"pwd", "otp"}}},
		{Type: identity.EventSignInSucceeded, User: "bo", Data: map[string]any{"amr": []any{"hwk", "user"}}},
		{Type: identity.EventUserUpdated, User: "ana"},
	} {
		e.At = at.Add(time.Duration(i) * time.Minute)
		log.RecordEvent(ctx, e)
	}
	page, next, err := log.SignIns(ctx, "ana", "", 2)
	if err != nil || len(page) != 2 || next == "" {
		t.Fatalf("first page = %+v %q %v, want 2 and a cursor", page, next, err)
	}
	if p := page[0]; p.Result != auditlog.SignInSucceeded || p.IP != "198.51.100.2" || p.UserAgent != "Firefox" || len(p.Methods) != 2 || p.Methods[1] != "otp" {
		t.Errorf("newest = %+v", p)
	}
	if p := page[1]; p.Result != auditlog.SignInThrottled || p.IP != "203.0.113.7" {
		t.Errorf("second = %+v", p)
	}
	rest, next, err := log.SignIns(ctx, "ana", next, 2)
	if err != nil || len(rest) != 1 || next != "" || rest[0].Result != auditlog.SignInFailed || rest[0].UserAgent != "curl/8" {
		t.Fatalf("last page = %+v %q %v", rest, next, err)
	}
	all, _, _ := log.List(ctx, identity.AuditQuery{Procedure: auditlog.AuditSignIn})
	if len(all) != 4 {
		t.Fatalf("%d sign-in records, want 4: other events stay out", len(all))
	}
	for _, r := range all {
		if r.Request == "" || strings.Contains(r.Request, `"login"`) {
			t.Errorf("record %s keeps %q; the typed login stays out of the audit", r.ID, r.Request)
		}
	}
}

func TestALinkMadeAtSignInIsAuditedWithItsTargetAndSource(t *testing.T) {
	ctx := context.Background()
	log := &auditlog.AuditLog{Store: memory.NewAudit()}
	log.RecordEvent(ctx, identity.Event{Type: identity.EventUserUpdated, User: "ana",
		Data: map[string]any{"linked": "oidc:https://idp.example", "subject": "sub-1", "ip": "203.0.113.7", "user_agent": "Firefox"}})
	all, _, _ := log.List(ctx, identity.AuditQuery{Procedure: auditlog.AuditSignInLink})
	if len(all) != 1 {
		t.Fatalf("%d records", len(all))
	}
	if r := all[0]; r.ActorID != "ana" || r.TargetKind != identity.AuditTargetUser || r.TargetID != "ana" || r.ClientIP != "203.0.113.7" ||
		!strings.Contains(r.Request, `"source":"oidc:https://idp.example"`) || !strings.Contains(r.Request, `"subject":"sub-1"`) {
		t.Fatalf("record %+v", r)
	}
}
