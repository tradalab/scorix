package identitytest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

// NoticesBackend opens a fresh empty NoticeStore for each test.
type NoticesBackend struct {
	New func(t *testing.T) identity.NoticeStore
}

// RunNotices runs the notice suite against b.
func RunNotices(t *testing.T, b NoticesBackend) {
	run(t, map[string]func(*testing.T, identity.NoticeStore){
		"TestANoticeComesBackWholeToItsUserOnly":              testNoticeRoundTrip,
		"TestANoticeWithTheSameDedupIsAddedOnce":              testNoticeDedup,
		"TestNoticesPageNewestFirstAndReadMarksOnlyTheOwners": testNoticePagesAndRead,
		"TestSweepDropsOnlyOlderNotices":                      testNoticeSweep,
		"TestUnreadCountsOnlyTheUsersOwnUnreadNotices":        testNoticeUnread,
		"TestDeleteNoticesDropsOnlyThatUsersNotices":          testNoticeDelete,
	}, func(t *testing.T) identity.NoticeStore { return b.New(t) })
}

func testNoticeDelete(t *testing.T, s identity.NoticeStore) {
	addNotices(t, s, notice(1, "ana"), notice(2, "ana"), notice(3, "bo"))
	ctx := context.Background()
	if n, err := s.DeleteNotices(ctx, "ana"); err != nil || n != 2 {
		t.Fatalf("DeleteNotices = %d %v, want 2", n, err)
	}
	ana, _, _ := s.Notices(ctx, identity.NoticeQuery{UserID: "ana"})
	bo, _, _ := s.Notices(ctx, identity.NoticeQuery{UserID: "bo"})
	if len(ana) != 0 || len(bo) != 1 {
		t.Fatalf("after DeleteNotices: ana %v, bo %v", ana, bo)
	}
}

func notice(n int, user string) identity.Notice {
	return identity.Notice{ID: fmt.Sprintf("n%03d", n), UserID: user, Kind: identity.NoticeCredential,
		Data: map[string]string{"change": "password"}, Created: t0.Add(time.Duration(n) * time.Minute)}
}

func addNotices(t *testing.T, s identity.NoticeStore, ns ...identity.Notice) {
	t.Helper()
	for _, n := range ns {
		if _, err := s.AddNotice(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
}

func noticeIDs(ns []identity.Notice) []string {
	out := []string{}
	for _, n := range ns {
		out = append(out, n.ID)
	}
	return out
}

func testNoticeRoundTrip(t *testing.T, s identity.NoticeStore) {
	addNotices(t, s, notice(1, "ana"), notice(2, "bo"))
	got, next, err := s.Notices(context.Background(), identity.NoticeQuery{UserID: "ana"})
	if err != nil || next != "" || len(got) != 1 {
		t.Fatalf("Notices = %+v %q %v", got, next, err)
	}
	if g := got[0]; g.ID != "n001" || g.Kind != identity.NoticeCredential || g.Data["change"] != "password" || !g.Created.Equal(t0.Add(time.Minute)) || !g.Read.IsZero() {
		t.Fatalf("notice = %+v", g)
	}
}

func testNoticeDedup(t *testing.T, s identity.NoticeStore) {
	a, b, c := notice(1, "ana"), notice(2, "ana"), notice(3, "bo")
	a.Dedup, b.Dedup, c.Dedup = "expiry:token:t1", "expiry:token:t1", "expiry:token:t1"
	for _, tc := range []struct {
		n    identity.Notice
		want bool
	}{{a, true}, {b, false}, {c, true}} {
		if added, err := s.AddNotice(context.Background(), tc.n); err != nil || added != tc.want {
			t.Fatalf("AddNotice(%s) = %v %v, want %v", tc.n.ID, added, err, tc.want)
		}
	}
	d, e := notice(4, "ana"), notice(5, "ana")
	addNotices(t, s, d, e)
	got, _, _ := s.Notices(context.Background(), identity.NoticeQuery{UserID: "ana"})
	if !slices.Equal(noticeIDs(got), []string{"n005", "n004", "n001"}) {
		t.Fatalf("ana's notices = %v", noticeIDs(got))
	}
}

func testNoticePagesAndRead(t *testing.T, s identity.NoticeStore) {
	for i := 1; i <= 5; i++ {
		addNotices(t, s, notice(i, "ana"))
	}
	addNotices(t, s, notice(9, "bo"))
	ctx := context.Background()
	page, next, err := s.Notices(ctx, identity.NoticeQuery{UserID: "ana", Limit: 2})
	if err != nil || !slices.Equal(noticeIDs(page), []string{"n005", "n004"}) || next == "" {
		t.Fatalf("first page = %v %q %v", noticeIDs(page), next, err)
	}
	page, _, _ = s.Notices(ctx, identity.NoticeQuery{UserID: "ana", Limit: 2, Cursor: next})
	if !slices.Equal(noticeIDs(page), []string{"n003", "n002"}) {
		t.Fatalf("second page = %v", noticeIDs(page))
	}
	if n, err := s.ReadNotices(ctx, "ana", []string{"n002", "n009"}, t0.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("ReadNotices = %d %v, want only ana's own", n, err)
	}
	unread, _, _ := s.Notices(ctx, identity.NoticeQuery{UserID: "ana", Unread: true})
	if !slices.Equal(noticeIDs(unread), []string{"n005", "n004", "n003", "n001"}) {
		t.Fatalf("unread = %v", noticeIDs(unread))
	}
	if n, _ := s.ReadNotices(ctx, "ana", nil, t0.Add(time.Hour)); n != 4 {
		t.Fatalf("read all = %d", n)
	}
	if bo, _, _ := s.Notices(ctx, identity.NoticeQuery{UserID: "bo", Unread: true}); len(bo) != 1 {
		t.Fatal("reading all of ana's marked bo's")
	}
}

func testNoticeUnread(t *testing.T, s identity.NoticeStore) {
	addNotices(t, s, notice(1, "ana"), notice(2, "ana"), notice(3, "ana"), notice(4, "bo"))
	ctx := context.Background()
	if _, err := s.ReadNotices(ctx, "ana", []string{"n002"}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]int{"ana": 2, "bo": 1, "cy": 0} {
		if n, err := s.UnreadNotices(ctx, user); err != nil || n != want {
			t.Errorf("UnreadNotices(%s) = %d %v, want %d", user, n, err, want)
		}
	}
}

func testNoticeSweep(t *testing.T, s identity.NoticeStore) {
	addNotices(t, s, notice(1, "ana"), notice(5, "ana"))
	if n, err := s.SweepNotices(context.Background(), t0.Add(3*time.Minute)); err != nil || n != 1 {
		t.Fatalf("SweepNotices = %d %v", n, err)
	}
}
