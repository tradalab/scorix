package identitytest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

// AuditBackend opens a fresh empty AuditStore for each test.
type AuditBackend struct {
	New func(t *testing.T) identity.AuditStore
}

// RunAudit runs the audit record suite against b.
func RunAudit(t *testing.T, b AuditBackend) {
	run(t, map[string]func(*testing.T, identity.AuditStore){
		"TestAStoredAuditRecordComesBackWhole":                       testAuditRoundTrip,
		"TestAuditPagesNewestFirstWithACursor":                       testAuditPages,
		"TestAuditFiltersByActorProcedureResource":                   testAuditFilters,
		"TestAuditFiltersByTimeRange":                                testAuditTimeRange,
		"TestAForgedAuditCursorIsRefused":                            testAuditBadCursor,
		"TestSweepDropsOnlyOlderRecords":                             testAuditSweep,
		"TestAuditKeepsAndFiltersTheActorsLogin":                     testAuditActorLogin,
		"TestAuditKeepsAndFiltersWhereACallCameFromAndWhomItActedOn": testAuditOriginTarget,
	}, func(t *testing.T) identity.AuditStore { return b.New(t) })
}

func record(n int) identity.AuditRecord {
	return identity.AuditRecord{
		ID:           fmt.Sprintf("r%03d", n),
		At:           t0.Add(time.Duration(n) * time.Minute),
		ActorKind:    "user",
		ActorID:      []string{"ana", "bo"}[n%2],
		Via:          "rest",
		Procedure:    []string{"orders.create", "orders.delete", "users.update"}[n%3],
		ResourceType: "order",
		ResourceID:   fmt.Sprintf("o%d", n%4),
		Decision:     identity.DecisionAllow,
		DurationMS:   int64(n),
	}
}

func appendAll(t *testing.T, s identity.AuditStore, records ...identity.AuditRecord) {
	t.Helper()
	for _, r := range records {
		if err := s.Append(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
}

func ids(records []identity.AuditRecord) []string {
	out := make([]string, 0, len(records))
	for _, r := range records {
		out = append(out, r.ID)
	}
	return out
}

func testAuditRoundTrip(t *testing.T, s identity.AuditStore) {
	r := identity.AuditRecord{
		ID: "a1", At: t0.Add(1500 * time.Microsecond), ActorKind: "user", ActorID: "ana",
		Act: []string{"user:bo", "agent:helper"}, Via: "mcp", Procedure: "orders.delete",
		ResourceType: "order", ResourceID: "o1", Decision: identity.DecisionDeny, Engine: "local",
		Mode: "enforcing", DurationMS: 12, ErrorCode: "denied", Request: `{"id":"o1","note":"[pii]"}`,
		ClientIP: "203.0.113.9", UserAgent: "Firefox", Credential: "session:ab12", TargetKind: identity.AuditTargetUser,
		TargetID: "bo", TargetLogin: "bo@example.com",
	}
	appendAll(t, s, r)
	got, next, err := s.List(context.Background(), identity.AuditQuery{})
	if err != nil || next != "" || len(got) != 1 {
		t.Fatalf("List = %+v %q %v, want the one record", got, next, err)
	}
	g := got[0]
	if !g.At.Equal(r.At) || !slices.Equal(g.Act, r.Act) {
		t.Fatalf("record = %+v, want %+v", g, r)
	}
	g.At, g.Act, r.At, r.Act = time.Time{}, nil, time.Time{}, nil
	if fmt.Sprint(g) != fmt.Sprint(r) {
		t.Fatalf("record = %+v, want %+v", g, r)
	}
}

func testAuditPages(t *testing.T, s identity.AuditStore) {
	ctx := context.Background()
	var want []string
	for n := range 7 {
		appendAll(t, s, record(n))
	}
	same := record(3)
	same.ID = "r003b"
	appendAll(t, s, same)
	want = []string{"r006", "r005", "r004", "r003b", "r003", "r002", "r001", "r000"}
	var got []string
	q := identity.AuditQuery{Limit: 3}
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("List never ended")
		}
		page, next, err := s.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 3 {
			t.Fatalf("a page of %d, want at most 3", len(page))
		}
		got = append(got, ids(page)...)
		if next == "" {
			break
		}
		q.Cursor = next
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}
}

func testAuditFilters(t *testing.T, s identity.AuditStore) {
	ctx := context.Background()
	for n := range 12 {
		appendAll(t, s, record(n))
	}
	for _, c := range []struct {
		q    identity.AuditQuery
		want []string
	}{
		{identity.AuditQuery{ActorKind: "user", ActorID: "bo", Procedure: "orders.create"}, []string{"r009", "r003"}},
		{identity.AuditQuery{ResourceType: "order", ResourceID: "o2"}, []string{"r010", "r006", "r002"}},
		{identity.AuditQuery{ActorID: "ana", ResourceID: "o0", Procedure: "users.update"}, []string{"r008"}},
		{identity.AuditQuery{ActorKind: "service"}, []string{}},
		{identity.AuditQuery{Decision: identity.DecisionDeny}, []string{}},
	} {
		got, next, err := s.List(ctx, c.q)
		if err != nil || next != "" || !slices.Equal(ids(got), c.want) {
			t.Errorf("List(%+v) = %v %q %v, want %v", c.q, ids(got), next, err, c.want)
		}
	}
}

func testAuditTimeRange(t *testing.T, s identity.AuditStore) {
	for n := range 6 {
		appendAll(t, s, record(n))
	}
	q := identity.AuditQuery{Since: record(2).At, Until: record(5).At}
	got, _, err := s.List(context.Background(), q)
	if want := []string{"r004", "r003", "r002"}; err != nil || !slices.Equal(ids(got), want) {
		t.Fatalf("List(since 2, until 5) = %v %v, want %v", ids(got), err, want)
	}
}

func testAuditBadCursor(t *testing.T, s identity.AuditStore) {
	for _, c := range []string{"!!", "AAAA",
		identity.AuditCursor(identity.AuditRecord{At: t0, ID: "\xff\xfe"}),
		identity.AuditCursor(identity.AuditRecord{At: t0, ID: "r\x00"}),
	} {
		if _, _, err := s.List(context.Background(), identity.AuditQuery{Cursor: c}); !errors.Is(err, identity.ErrBadCursor) {
			t.Errorf("List(cursor %q) = %v, want ErrBadCursor", c, err)
		}
	}
}

func testAuditSweep(t *testing.T, s identity.AuditStore) {
	ctx := context.Background()
	for n := range 5 {
		appendAll(t, s, record(n))
	}
	n, err := s.Sweep(ctx, record(2).At)
	if err != nil || n != 2 {
		t.Fatalf("Sweep = %d %v, want 2", n, err)
	}
	got, _, err := s.List(ctx, identity.AuditQuery{})
	if want := []string{"r004", "r003", "r002"}; err != nil || !slices.Equal(ids(got), want) {
		t.Fatalf("after Sweep = %v %v, want %v", ids(got), err, want)
	}
}

func testAuditActorLogin(t *testing.T, s identity.AuditStore) {
	old, now, other := record(1), record(2), record(3)
	old.ActorID, old.ActorLogin, old.ActorName = "gone", "ana", "Ana"
	now.ActorID, now.ActorLogin = "id-ana", "ana2"
	other.ActorID, other.ActorLogin = "id-bo", "bo"
	appendAll(t, s, old, now, other)
	got, _, err := s.List(context.Background(), identity.AuditQuery{ActorLogin: "ana", ActorLoginID: "id-ana"})
	if err != nil || !slices.Equal(ids(got), []string{now.ID, old.ID}) || got[1].ActorName != "Ana" {
		t.Fatalf("by login and its id now = %+v %v", got, err)
	}
	got, _, _ = s.List(context.Background(), identity.AuditQuery{ActorLogin: "ana"})
	if !slices.Equal(ids(got), []string{old.ID}) {
		t.Fatalf("by login alone = %v", ids(got))
	}
}

func testAuditOriginTarget(t *testing.T, s identity.AuditStore) {
	a, b, c := record(1), record(2), record(3)
	a.ClientIP, a.Credential, a.TargetKind, a.TargetID, a.TargetLogin = "203.0.113.9", "session:h1", identity.AuditTargetUser, "u1", "ana"
	b.ClientIP, b.Credential, b.TargetKind, b.TargetID, b.TargetLogin = "198.51.100.7", "token:t1", identity.AuditTargetUser, "u2", "bo"
	c.ClientIP, c.Credential, c.TargetKind, c.TargetID, c.TargetLogin = "203.0.113.9", "token:t1", "team", "t9", ""
	appendAll(t, s, a, b, c)
	for name, tc := range map[string]struct {
		q    identity.AuditQuery
		want []string
	}{
		"ip":                 {identity.AuditQuery{ClientIP: "203.0.113.9"}, []string{c.ID, a.ID}},
		"credential":         {identity.AuditQuery{Credential: "token:t1"}, []string{c.ID, b.ID}},
		"target kind":        {identity.AuditQuery{TargetKind: "team"}, []string{c.ID}},
		"target id":          {identity.AuditQuery{TargetKind: identity.AuditTargetUser, TargetID: "u2"}, []string{b.ID}},
		"target login":       {identity.AuditQuery{TargetLogin: "ana"}, []string{a.ID}},
		"target login or id": {identity.AuditQuery{TargetLogin: "renamed", TargetLoginID: "u2"}, []string{b.ID}},
	} {
		got, _, err := s.List(context.Background(), tc.q)
		if err != nil || !slices.Equal(ids(got), tc.want) {
			t.Errorf("%s: List = %v %v, want %v", name, ids(got), err, tc.want)
		}
	}
}
