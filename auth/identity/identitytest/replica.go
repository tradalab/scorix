package identitytest

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

// OutboxBackend opens a fresh empty Outbox for each test; Again opens a second instance on the
// same data, as another replica would, or returns the first for an outbox in memory. Joins says
// Add writes through the transaction of the unit of work (identity.Atomic) it is called in.
type OutboxBackend struct {
	New   func(t *testing.T) (first identity.Outbox, again func() identity.Outbox)
	Joins bool
}

// RunOutbox runs the outbox suite against b.
func RunOutbox(t *testing.T, b OutboxBackend) {
	run(t, map[string]func(*testing.T, OutboxBackend){
		"TestAnAddedEventIsClaimedWholeWithItsDeliveryID":       testOutboxRoundTrip,
		"TestAClaimedEntryIsLeasedUntilTheLeaseEnds":            testOutboxLease,
		"TestADeliveredEntryIsGone":                             testOutboxDelivered,
		"TestARetriedEntryWaitsCountsAndKeepsItsDeliveryID":     testOutboxRetry,
		"TestAGivenUpEntryIsNeverClaimedAgain":                  testOutboxGiveUp,
		"TestClaimTakesTheOldestFirstUpToTheLimit":              testOutboxOrder,
		"TestTwoReplicasClaimingAtOnceNeverShareAnEntry":        testOutboxReplicas,
		"TestAnAddInsideAFailedUnitStaysOnlyIfNothingRollsBack": testOutboxRollback,
		"TestEveryEntryOfOneEventPerSinkHasItsOwnDeliveryID":    testOutboxPerSink,
		"TestAnEntryClaimedByOneReplicaIsNotClaimedByAnother":   testOutboxLeaseAcross,
	}, func(*testing.T) OutboxBackend { return b })
}

var outboxT0 = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

func outboxEvent(user string) identity.Event {
	return identity.Event{Type: identity.EventUserCreated, Actor: kernel.Principal{Kind: kernel.User, ID: "admin"}, User: user,
		At: outboxT0, Data: map[string]any{"login": user}}
}

func addEvent(t *testing.T, o identity.Outbox, sink string, e identity.Event) {
	t.Helper()
	if err := o.Add(context.Background(), sink, e); err != nil {
		t.Fatal(err)
	}
}

func claimOutbox(t *testing.T, o identity.Outbox, at time.Time, limit int) []identity.OutboxEntry {
	t.Helper()
	es, err := o.Claim(context.Background(), at, time.Minute, limit)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func testOutboxRoundTrip(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	addEvent(t, o, "hook", outboxEvent("ana"))
	es := claimOutbox(t, o, time.Now(), 10)
	if len(es) != 1 {
		t.Fatalf("claimed %d entries, want 1", len(es))
	}
	e := es[0]
	if e.Sink != "hook" || e.DeliveryID == "" || e.Attempts != 0 || e.Event.Type != identity.EventUserCreated || e.Event.User != "ana" ||
		e.Event.Actor.ID != "admin" || e.Event.Actor.Kind != kernel.User || !e.Event.At.Equal(outboxT0) || e.Event.Data["login"] != "ana" {
		t.Fatalf("claimed %+v", e)
	}
}

func testOutboxLease(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	addEvent(t, o, "hook", outboxEvent("ana"))
	now := time.Now()
	first := claimOutbox(t, o, now, 10)
	if len(first) != 1 {
		t.Fatalf("claimed %d, want 1", len(first))
	}
	if again := claimOutbox(t, o, now.Add(30*time.Second), 10); len(again) != 0 {
		t.Fatalf("a leased entry was claimed again inside its lease: %+v", again)
	}
	after := claimOutbox(t, o, now.Add(2*time.Minute), 10)
	if len(after) != 1 || after[0].DeliveryID != first[0].DeliveryID {
		t.Fatalf("after the lease ended claimed %+v; want the same entry", after)
	}
}

func testOutboxDelivered(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	addEvent(t, o, "hook", outboxEvent("ana"))
	now := time.Now()
	es := claimOutbox(t, o, now, 10)
	if err := o.Delivered(context.Background(), es[0].ID); err != nil {
		t.Fatal(err)
	}
	if left := claimOutbox(t, o, now.Add(time.Hour), 10); len(left) != 0 {
		t.Fatalf("a delivered entry came back: %+v", left)
	}
}

func testOutboxRetry(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	addEvent(t, o, "hook", outboxEvent("ana"))
	now := time.Now()
	es := claimOutbox(t, o, now, 10)
	next := now.Add(10 * time.Minute)
	if err := o.Retry(context.Background(), es[0].ID, next, "503 from the receiver"); err != nil {
		t.Fatal(err)
	}
	if early := claimOutbox(t, o, now.Add(5*time.Minute), 10); len(early) != 0 {
		t.Fatalf("a retried entry was claimed before its next attempt: %+v", early)
	}
	due := claimOutbox(t, o, next, 10)
	if len(due) != 1 || due[0].Attempts != 1 || due[0].LastError != "503 from the receiver" || due[0].DeliveryID != es[0].DeliveryID {
		t.Fatalf("at its next attempt claimed %+v", due)
	}
}

func testOutboxGiveUp(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	addEvent(t, o, "hook", outboxEvent("ana"))
	now := time.Now()
	es := claimOutbox(t, o, now, 10)
	if err := o.Retry(context.Background(), es[0].ID, time.Time{}, "gone"); err != nil {
		t.Fatal(err)
	}
	if later := claimOutbox(t, o, now.Add(1000*time.Hour), 10); len(later) != 0 {
		t.Fatalf("a given-up entry was claimed: %+v", later)
	}
}

func testOutboxOrder(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	for _, u := range []string{"u1", "u2", "u3", "u4", "u5"} {
		addEvent(t, o, "hook", outboxEvent(u))
	}
	now := time.Now()
	first := claimOutbox(t, o, now, 3)
	second := claimOutbox(t, o, now, 3)
	var got []string
	for _, e := range append(first, second...) {
		got = append(got, e.Event.User)
	}
	if len(first) != 3 || !slices.Equal(got, []string{"u1", "u2", "u3", "u4", "u5"}) {
		t.Fatalf("claimed %v in batches of %d and %d; want u1..u5 oldest first, three then two", got, len(first), len(second))
	}
}

func testOutboxReplicas(t *testing.T, b OutboxBackend) {
	o, again := b.New(t)
	replicas := []identity.Outbox{o, again()}
	const n = 40
	for i := range n {
		addEvent(t, o, "hook", outboxEvent("u"+string(rune('A'+i%26))+string(rune('a'+i/26))))
	}
	var (
		mu   sync.Mutex
		seen = map[int64]int{}
		wg   sync.WaitGroup
		now  = time.Now()
	)
	for i := range 8 {
		wg.Go(func() {
			es, err := replicas[i%2].Claim(context.Background(), now, time.Minute, 10)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			for _, e := range es {
				seen[e.ID]++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("claimed %d distinct entries of %d", len(seen), n)
	}
	for id, c := range seen {
		if c != 1 {
			t.Fatalf("entry %d went to %d claimers", id, c)
		}
	}
}

func testOutboxLeaseAcross(t *testing.T, b OutboxBackend) {
	o, again := b.New(t)
	addEvent(t, o, "hook", outboxEvent("ana"))
	now := time.Now()
	if es := claimOutbox(t, o, now, 10); len(es) != 1 {
		t.Fatalf("claimed %d, want 1", len(es))
	}
	if es := claimOutbox(t, again(), now.Add(time.Second), 10); len(es) != 0 {
		t.Fatalf("a second replica claimed a leased entry: %+v", es)
	}
}

func testOutboxRollback(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	ctx, end := identity.Atomic(context.Background())
	if err := o.Add(ctx, "hook", outboxEvent("ghost")); err != nil {
		t.Fatal(err)
	}
	if !identity.Abort(ctx, errBoom) {
		t.Fatal("Abort found no unit")
	}
	var err error
	end(&err)
	if err == nil {
		t.Fatal("an aborted unit ended without an error")
	}
	want := 1
	if b.Joins {
		want = 0
	}
	if es := claimOutbox(t, o, time.Now(), 10); len(es) != want {
		t.Fatalf("after a failed unit %d entries were claimed, want %d: a store that joins the unit rolls the entry back, one that does not keeps it as its change was kept", len(es), want)
	}
}

func testOutboxPerSink(t *testing.T, b OutboxBackend) {
	o, _ := b.New(t)
	e := outboxEvent("ana")
	addEvent(t, o, "a", e)
	addEvent(t, o, "b", e)
	es := claimOutbox(t, o, time.Now(), 10)
	if len(es) != 2 || es[0].DeliveryID == es[1].DeliveryID || es[0].Sink == es[1].Sink {
		t.Fatalf("claimed %+v; want one entry per sink with its own delivery id", es)
	}
}

type boom struct{}

func (boom) Error() string { return "boom" }

var errBoom error = boom{}

// BusBackend opens a fresh Bus for each test; Again opens a second one that reaches the same
// subscribers, as another replica would, or returns the first for a bus in one process.
type BusBackend struct {
	New func(t *testing.T) (first identity.Bus, again func() identity.Bus)
}

// RunBus runs the invalidation bus suite against b.
func RunBus(t *testing.T, b BusBackend) {
	run(t, map[string]func(*testing.T, BusBackend){
		"TestAPublishReachesEverySubscriberIncludingItsOwn": testBusFanOut,
		"TestAStoppedSubscriberHearsNothingMore":            testBusStop,
		"TestAPublishOnOneReplicaReachesAnother":            testBusReplicas,
	}, func(*testing.T) BusBackend { return b })
}

type heard struct {
	mu  sync.Mutex
	got []string
}

func (h *heard) fn(kind, id string) {
	h.mu.Lock()
	h.got = append(h.got, kind+":"+id)
	h.mu.Unlock()
}

func (h *heard) has(want string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.got, want)
}

func (h *heard) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.got)
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("not within 3s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func testBusFanOut(t *testing.T, b BusBackend) {
	bus, _ := b.New(t)
	var one, two heard
	defer bus.Subscribe(one.fn)()
	defer bus.Subscribe(two.fn)()
	if err := bus.Publish(context.Background(), identity.InvalidateStamp, "ana"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return one.has("stamp:ana") && two.has("stamp:ana") })
}

func testBusStop(t *testing.T, b BusBackend) {
	bus, _ := b.New(t)
	var gone, stays heard
	stop := bus.Subscribe(gone.fn)
	defer bus.Subscribe(stays.fn)()
	stop()
	if err := bus.Publish(context.Background(), identity.InvalidateDecisions, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return stays.count() > 0 })
	if gone.count() != 0 {
		t.Fatalf("a stopped subscriber heard %v", gone.got)
	}
}

func testBusReplicas(t *testing.T, b BusBackend) {
	bus, again := b.New(t)
	other := again()
	var h heard
	defer other.Subscribe(h.fn)()
	if err := bus.Publish(context.Background(), identity.InvalidateStamp, "bo"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return h.has("stamp:bo") })
}

// JobsBackend opens fresh JobClaimers on one empty store: one per replica.
type JobsBackend struct {
	New func(t *testing.T, replicas int) []identity.JobClaimer
}

// RunJobs runs the once-per-period job claim suite against b.
func RunJobs(t *testing.T, b JobsBackend) {
	run(t, map[string]func(*testing.T, JobsBackend){
		"TestOneOfManyReplicasClaimsAJobInAPeriod": testJobOnce,
		"TestAJobIsClaimableAgainAfterItsPeriod":   testJobNextPeriod,
		"TestJobsAreClaimedApart":                  testJobsApart,
	}, func(*testing.T) JobsBackend { return b })
}

var jobDay = time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)

func claimJob(t *testing.T, replicas []identity.JobClaimer, job string, at time.Time) int {
	t.Helper()
	var won atomic.Int64
	var wg sync.WaitGroup
	for i := range 9 {
		wg.Go(func() {
			ok, err := replicas[i%len(replicas)].ClaimJob(context.Background(), job, at.Add(time.Duration(i)*time.Second), 24*time.Hour)
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		})
	}
	wg.Wait()
	return int(won.Load())
}

func testJobOnce(t *testing.T, b JobsBackend) {
	rs := b.New(t, 3)
	if n := claimJob(t, rs, "sweep", jobDay); n != 1 {
		t.Fatalf("%d replicas claimed the job, want 1", n)
	}
	if n := claimJob(t, rs, "sweep", jobDay.Add(23*time.Hour)); n != 0 {
		t.Fatalf("%d replicas claimed it again within the period", n)
	}
}

func testJobNextPeriod(t *testing.T, b JobsBackend) {
	rs := b.New(t, 2)
	if n := claimJob(t, rs, "sweep", jobDay); n != 1 {
		t.Fatalf("first period: %d claims", n)
	}
	if n := claimJob(t, rs, "sweep", jobDay.Add(25*time.Hour)); n != 1 {
		t.Fatalf("next period: %d claims, want 1", n)
	}
}

func testJobsApart(t *testing.T, b JobsBackend) {
	rs := b.New(t, 2)
	if n := claimJob(t, rs, "sweep", jobDay); n != 1 {
		t.Fatalf("sweep: %d claims", n)
	}
	if n := claimJob(t, rs, "audit", jobDay.Add(time.Hour)); n != 1 {
		t.Fatalf("another job: %d claims, want 1", n)
	}
}

// HoldBackend opens ThrottleHolders on one fresh store, one per replica. Exclusive says a hold
// keeps every other replica waiting on its key; a store for one process may hold nothing.
type HoldBackend struct {
	New       func(t *testing.T, replicas int) []identity.ThrottleHolder
	Exclusive bool
}

// RunThrottleHolds runs the throttle hold suite against b.
func RunThrottleHolds(t *testing.T, b HoldBackend) {
	tests := map[string]func(*testing.T, HoldBackend){
		"TestAReleaseCanBeCalledTwice":             testHoldReleaseTwice,
		"TestAHoldOnOneKeyNeverWaitsOnAnotherKey":  testHoldOtherKey,
		"TestAttemptsOnOneKeyRunOneAtATime":        testHoldExclusive,
		"TestAHoldWhoseContextEndsWhileWaitingErr": testHoldGivesUp,
	}
	run(t, tests, func(*testing.T) HoldBackend { return b })
}

func hold(t *testing.T, h identity.ThrottleHolder, ctx context.Context, key string) func() {
	t.Helper()
	release, err := h.HoldThrottle(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

func testHoldReleaseTwice(t *testing.T, b HoldBackend) {
	hs := b.New(t, 1)
	release := hold(t, hs[0], context.Background(), identity.AccountKey("ana"))
	release()
	release()
	hold(t, hs[0], context.Background(), identity.AccountKey("ana"))()
}

func testHoldOtherKey(t *testing.T, b HoldBackend) {
	hs := b.New(t, 2)
	defer hold(t, hs[0], context.Background(), identity.AccountKey("ana"))()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	hold(t, hs[1], ctx, identity.AccountKey("bo"))()
}

func testHoldExclusive(t *testing.T, b HoldBackend) {
	if !b.Exclusive {
		t.Skip("this store holds nothing across replicas")
	}
	hs := b.New(t, 2)
	var inside, most atomic.Int64
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			release, err := hs[i%2].HoldThrottle(context.Background(), identity.AccountKey("cy"))
			if err != nil {
				t.Error(err)
				return
			}
			now := inside.Add(1)
			for m := most.Load(); now > m && !most.CompareAndSwap(m, now); m = most.Load() {
			}
			time.Sleep(10 * time.Millisecond)
			inside.Add(-1)
			release()
		})
	}
	wg.Wait()
	if most.Load() != 1 {
		t.Fatalf("%d attempts on one key ran together", most.Load())
	}
}

func testHoldGivesUp(t *testing.T, b HoldBackend) {
	if !b.Exclusive {
		t.Skip("this store holds nothing across replicas")
	}
	hs := b.New(t, 2)
	defer hold(t, hs[0], context.Background(), identity.AccountKey("di"))()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if release, err := hs[1].HoldThrottle(ctx, identity.AccountKey("di")); err == nil {
		release()
		t.Fatal("a second replica took a held key")
	}
}
