package auditlog_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/identity/identitytest"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
)

var start = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

func TestMemoryAudit(t *testing.T) {
	identitytest.RunAudit(t, identitytest.AuditBackend{New: func(*testing.T) identity.AuditStore { return memory.NewAudit() }})
}

func TestAnAuditedCallIsStoredWithItsRequestRedacted(t *testing.T) {
	store := memory.NewAudit()
	log := auditlog.SQLAuditor(store, 0)
	log.Now = func() time.Time { return start }
	ctx := kernel.WithVia(context.Background(), kernel.ViaMCP)
	ctx = kernel.WithAct(ctx, []kernel.Principal{{Kind: kernel.User, ID: "bo"}})
	auditor := log.Auditor()
	auditor(ctx, kernel.Audit{
		Transport: "mcp",
		Procedure: "accounts.update",
		Principal: kernel.Principal{Kind: kernel.Agent, ID: "helper"},
		Request:   &redactpb.Owner{Email: "ana@example.com", Password: "hunter2", Team: "ops"},
		Duration:  1500 * time.Millisecond,
		Err:       fault.New(fault.CodeDenied, "no"),
	})
	got, _, err := store.List(context.Background(), identity.AuditQuery{})
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %+v %v", got, err)
	}
	r := got[0]
	switch {
	case r.ActorKind != string(kernel.Agent) || r.ActorID != "helper" || !slices.Equal(r.Act, []string{"user:bo"}):
		t.Errorf("actor = %s %s %v", r.ActorKind, r.ActorID, r.Act)
	case r.Via != "mcp" || r.Procedure != "accounts.update" || r.DurationMS != 1500 || !r.At.Equal(start):
		t.Errorf("call = %+v", r)
	case r.Decision != identity.DecisionDeny || r.ErrorCode != fault.CodeDenied:
		t.Errorf("outcome = %s %s", r.Decision, r.ErrorCode)
	case strings.Contains(r.Request, "hunter2") || strings.Contains(r.Request, "ana@example.com") || !strings.Contains(r.Request, `"team":"ops"`):
		t.Errorf("request = %s, want the secret gone, the PII masked and the rest kept", r.Request)
	}
}

func TestAJSONRequestIsStoredAsTheTransportRedactedIt(t *testing.T) {
	store := memory.NewAudit()
	auditlog.SQLAuditor(store, 0).Record(context.Background(), kernel.Audit{Transport: "ws", Procedure: "team:join", Body: json.RawMessage(`{ "team": "ops" }`)})
	got, _, err := store.List(context.Background(), identity.AuditQuery{})
	if err != nil || len(got) != 1 || got[0].Request != `{"team":"ops"}` {
		t.Fatalf("List = %+v %v", got, err)
	}
}

func TestAnAuditedCallThatSucceededIsAllowedAndOneThatFailedLaterHasNoDecision(t *testing.T) {
	store := memory.NewAudit()
	log := auditlog.SQLAuditor(store, 0)
	log.Record(context.Background(), kernel.Audit{Transport: "rest", Procedure: "a"})
	log.Record(context.Background(), kernel.Audit{Transport: "rest", Procedure: "b", Err: errors.New("boom")})
	got, _, _ := store.List(context.Background(), identity.AuditQuery{})
	by := map[string]identity.AuditRecord{}
	for _, r := range got {
		by[r.Procedure] = r
	}
	if by["a"].Decision != identity.DecisionAllow || by["a"].Via != "rest" {
		t.Errorf("a = %+v", by["a"])
	}
	if by["b"].Decision != "" || by["b"].ErrorCode != fault.CodeInternal {
		t.Errorf("b = %+v", by["b"])
	}
}

func TestAuditSweepKeepsNinetyDaysByDefault(t *testing.T) {
	ctx := context.Background()
	store := memory.NewAudit()
	for i, at := range []time.Time{start.Add(-91 * 24 * time.Hour), start.Add(-89 * 24 * time.Hour)} {
		if err := store.Append(ctx, identity.AuditRecord{ID: string(rune('a' + i)), At: at}); err != nil {
			t.Fatal(err)
		}
	}
	log := auditlog.SQLAuditor(store, 0)
	log.Now = func() time.Time { return start }
	if n, err := log.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("Sweep = %d %v, want 1", n, err)
	}
	log.Retention = time.Hour
	if n, err := log.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("Sweep with a one hour retention = %d %v, want 1", n, err)
	}
}

func TestAuditExportsEveryMatchingRecordAsJSONLines(t *testing.T) {
	ctx := context.Background()
	store := memory.NewAudit()
	for i := range 1203 {
		proc := "orders.read"
		if i%3 == 0 {
			proc = "orders.delete"
		}
		if err := store.Append(ctx, identity.AuditRecord{ID: identity.NewID(), At: start.Add(time.Duration(i) * time.Second), Procedure: proc}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := auditlog.SQLAuditor(store, 0).Export(ctx, &out, identity.AuditQuery{Procedure: "orders.delete"}); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(&out)
	n := 0
	var last time.Time
	for sc.Scan() {
		var r identity.AuditRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("line %d: %v", n, err)
		}
		if r.Procedure != "orders.delete" || (!last.IsZero() && !r.At.Before(last)) {
			t.Fatalf("line %d = %+v, out of filter or order", n, r)
		}
		last = r.At
		n++
	}
	if n != 401 {
		t.Fatalf("%d lines, want 401", n)
	}
}
