package kafka

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logs) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func (l *logs) into(ctx context.Context) context.Context {
	return observe.WithLogger(ctx, slog.New(slog.NewTextHandler(l, nil)))
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for by := time.Now().Add(30 * time.Second); time.Now().Before(by); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never saw %s", what)
}

type bus struct {
	t    *testing.T
	cfg  Config
	cl   *Client
	name string
}

func newBus(t *testing.T) *bus {
	t.Helper()
	t.Parallel()
	c := broker(t, "SCORIX_TEST_KAFKA")
	cl, err := Open(context.Background(), c, "", kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return &bus{t: t, cfg: c, cl: cl, name: strings.ToLower(t.Name()) + time.Now().Format("-150405.000000")}
}

func (b *bus) topic(suffix string, partitions int32) string {
	b.t.Helper()
	name := b.name + suffix
	req := kmsg.NewPtrCreateTopicsRequest()
	topic := kmsg.NewCreateTopicsRequestTopic()
	topic.Topic, topic.NumPartitions, topic.ReplicationFactor = name, partitions, 1
	req.Topics = append(req.Topics, topic)
	res, err := req.RequestWith(context.Background(), b.cl)
	if err == nil {
		err = kerr.ErrorForCode(res.Topics[0].ErrorCode)
	}
	if err != nil {
		b.t.Fatal(err)
	}
	return name
}

func (b *bus) send(topic string, partition int32, values ...string) {
	b.t.Helper()
	var rs []*Record
	for _, v := range values {
		rs = append(rs, &Record{Topic: topic, Partition: partition, Key: []byte("k"), Value: []byte(v), Headers: []kgo.RecordHeader{{Key: "traceparent", Value: []byte("tp-" + v)}}})
	}
	if err := b.cl.ProduceSync(context.Background(), rs...).FirstErr(); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bus) consumer(ctx context.Context, opt ConsumerOptions, opts ...Opt) *Consumer {
	b.t.Helper()
	if opt.Group == "" {
		opt.Group = b.name
	}
	if opt.DeadLetter == "" {
		opt.Discard = true
	}
	if opt.Backoff == nil {
		opt.Backoff = func(int) time.Duration { return time.Millisecond }
	}
	c, err := NewConsumer(ctx, b.cfg, "", opt, opts...)
	if err != nil {
		b.t.Fatal(err)
	}
	return c
}

func (b *bus) run(ctx context.Context, c *Consumer) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				b.t.Errorf("Run = %v", err)
			}
		case <-time.After(40 * time.Second):
			b.t.Error("Run did not return")
		}
	})
	b.t.Cleanup(stop)
	return stop
}

func (b *bus) committed(topic string, partition int32) int64 {
	b.t.Helper()
	req := kmsg.NewPtrOffsetFetchRequest()
	req.Group = b.name
	at := kmsg.NewOffsetFetchRequestTopic()
	at.Topic, at.Partitions = topic, []int32{partition}
	req.Topics = append(req.Topics, at)
	g := kmsg.NewOffsetFetchRequestGroup()
	g.Group = b.name
	gt := kmsg.NewOffsetFetchRequestGroupTopic()
	gt.Topic, gt.Partitions = topic, []int32{partition}
	g.Topics = append(g.Topics, gt)
	req.Groups = append(req.Groups, g)
	res, err := req.RequestWith(context.Background(), b.cl)
	if err != nil {
		b.t.Fatal(err)
	}
	if len(res.Groups) > 0 {
		return res.Groups[0].Topics[0].Partitions[0].Offset
	}
	return res.Topics[0].Partitions[0].Offset
}

func (b *bus) read(topic string, n int) []*Record {
	b.t.Helper()
	cl, err := Open(context.Background(), b.cfg, "", kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		b.t.Fatal(err)
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var rs []*Record
	for len(rs) < n && ctx.Err() == nil {
		rs = append(rs, cl.PollFetches(ctx).Records()...)
	}
	if len(rs) != n {
		b.t.Fatalf("%s has %d records, want %d", topic, len(rs), n)
	}
	return rs
}

func numbers(from, to int) []string {
	var s []string
	for i := from; i < to; i++ {
		s = append(s, fmt.Sprint(i))
	}
	return s
}

type seen struct {
	mu sync.Mutex
	by map[int32][]string
}

func (s *seen) add(r *Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by == nil {
		s.by = map[int32][]string{}
	}
	s.by[r.Partition] = append(s.by[r.Partition], string(r.Value))
}

func (s *seen) of(p int32) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.by[p])
}

func TestAConsumerRefusesOptionsThatWouldLoseRecords(t *testing.T) {
	for name, c := range map[string]struct {
		opt  ConsumerOptions
		want string
	}{
		"no group":             {ConsumerOptions{Discard: true}, "Group is required"},
		"nowhere to give up":   {ConsumerOptions{Group: "g"}, "DeadLetter and Discard"},
		"two places to end up": {ConsumerOptions{Group: "g", DeadLetter: "d", Discard: true}, "DeadLetter and Discard"},
	} {
		if _, err := NewConsumer(context.Background(), cfg("127.0.0.1:1"), "", c.opt); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestATopicHandledTwiceOrTheDeadLetterItselfPanics(t *testing.T) {
	fn := func(context.Context, *Record) error { return nil }
	for name, c := range map[string]struct {
		c    *Consumer
		want string
	}{
		"twice":       {&Consumer{handlers: map[string]func(context.Context, *Record) error{"a": fn}}, "handled twice"},
		"dead letter": {&Consumer{opt: ConsumerOptions{DeadLetter: "a"}}, "circle"},
		"after Run":   {&Consumer{started: true}, "after Run"},
	} {
		func() {
			defer func() {
				if v := recover(); v == nil || !strings.Contains(fmt.Sprint(v), c.want) {
					t.Errorf("%s: %v", name, v)
				}
			}()
			HandleRecord(c.c, "a", fn)
		}()
	}
}

type final bool

func (final) Error() string     { return "final" }
func (f final) Permanent() bool { return bool(f) }

func TestAnErrorOfAnotherPackageMayCallItselfPermanent(t *testing.T) {
	for err, want := range map[error]bool{final(true): true, final(false): false, errors.New("x"): false} {
		if got := isPermanent(fmt.Errorf("wrapped: %w", err)); got != want {
			t.Errorf("%#v: %v", err, got)
		}
	}
	if Permanent(nil) != nil {
		t.Error("nil became an error")
	}
}

func TestTheDefaultBackoffDoublesUpToThirtySeconds(t *testing.T) {
	for n, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 5: 16 * time.Second, 6: 30 * time.Second, 500: 30 * time.Second} {
		if got := backoff(n); got != want {
			t.Errorf("after attempt %d: %v, want %v", n, got, want)
		}
	}
}

func TestEveryRecordRunsOnceInPartitionOrderAndIsCommitted(t *testing.T) {
	b := newBus(t)
	const each = 3 * queueLimit
	topic := b.topic("", 3)
	for p := range int32(3) {
		b.send(topic, p, numbers(0, each)...)
	}
	var got seen
	var running, most atomic.Int32
	hold := make(chan struct{})
	c := b.consumer(context.Background(), ConsumerOptions{Concurrency: 2})
	HandleRecord(c, topic, func(ctx context.Context, r *Record) error {
		most.Store(max(most.Load(), running.Add(1)))
		defer running.Add(-1)
		<-hold
		got.add(r)
		return nil
	})
	stop := b.run(context.Background(), c)
	eventually(t, "a partition paused at its queue limit", func() bool { return len(c.cl.PauseFetchPartitions(nil)[topic]) > 0 })
	close(hold)
	eventually(t, "every record", func() bool { return len(got.of(0))+len(got.of(1))+len(got.of(2)) >= 3*each })
	stop()
	for p := range int32(3) {
		if !slices.Equal(got.of(p), numbers(0, each)) {
			t.Errorf("partition %d ran %d records, or out of order", p, len(got.of(p)))
		}
		if at := b.committed(topic, p); at != each {
			t.Errorf("partition %d committed %d, want %d", p, at, each)
		}
	}
	if most.Load() != 2 {
		t.Errorf("%d handlers at once, want 2", most.Load())
	}
}

func TestAFailingRecordIsRetriedInPlaceAndThenDeadLettered(t *testing.T) {
	b := newBus(t)
	topic, dead := b.topic("", 1), b.topic("-dlq", 1)
	b.send(topic, 0, "flaky", "poison", "permanent", "panics", "slow", "fine")
	tries := map[string]int{}
	var got seen
	c := b.consumer(context.Background(), ConsumerOptions{DeadLetter: dead, MaxAttempts: 3, Timeout: time.Second})
	HandleRecord(c, topic, func(ctx context.Context, r *Record) error {
		v := string(r.Value)
		tries[v]++
		switch {
		case v == "flaky" && tries[v] < 3:
			return errors.New("later")
		case v == "poison":
			return errors.New("bad \xff" + strings.Repeat("x", 2*errorSize))
		case v == "permanent":
			return fmt.Errorf("wrapped: %w", Permanent(errors.New("never")))
		case v == "panics":
			panic("boom")
		case v == "slow":
			<-ctx.Done()
			return ctx.Err()
		}
		got.add(r)
		return nil
	})
	stop := b.run(context.Background(), c)
	eventually(t, "the last record", func() bool { return slices.Contains(got.of(0), "fine") })
	stop()
	if want := map[string]int{"flaky": 3, "poison": 3, "permanent": 1, "panics": 3, "slow": 3, "fine": 1}; !maps.Equal(tries, want) {
		t.Errorf("tried %v, want %v", tries, want)
	}
	if at := b.committed(topic, 0); at != 6 {
		t.Errorf("committed %d", at)
	}
	for i, r := range b.read(dead, 4) {
		h := map[string]string{}
		for _, kv := range r.Headers {
			h[kv.Key] = string(kv.Value)
		}
		v := []string{"poison", "permanent", "panics", "slow"}[i]
		if string(r.Value) != v || string(r.Key) != "k" || h["traceparent"] != "tp-"+v || h["scorix-dlq-topic"] != topic || h["scorix-dlq-group"] != b.name ||
			h["scorix-dlq-partition"] != "0" || h["scorix-dlq-offset"] != fmt.Sprint(i+1) || h["scorix-dlq-attempts"] != fmt.Sprint(tries[v]) {
			t.Errorf("%s: %q %q %v", v, r.Key, r.Value, h)
		}
		if why := h["scorix-dlq-error"]; why == "" || len(why) > errorSize {
			t.Errorf("%s: error header of %d bytes", v, len(why))
		}
	}
}

func TestAProtoHandlerGetsItsMessageAndAValueThatIsNotOneIsGivenUpAtOnce(t *testing.T) {
	b := newBus(t)
	topic, dead := b.topic("", 1), b.topic("-dlq", 1)
	good, err := proto.Marshal(durationpb.New(90 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	b.send(topic, 0, "\xff\xff\xff", string(good))
	got := make(chan int64, 4)
	c := b.consumer(context.Background(), ConsumerOptions{DeadLetter: dead})
	Handle(c, topic, func(ctx context.Context, d *durationpb.Duration) error {
		if r, ok := RecordFrom(ctx); !ok || string(r.Key) != "k" || r.Offset != 1 {
			t.Errorf("record %+v", r)
		}
		got <- d.Seconds
		return nil
	})
	Handle(c, b.topic("-other", 1), func(context.Context, *wrapperspb.StringValue) error { return nil })
	b.run(context.Background(), c)
	select {
	case s := <-got:
		if s != 90 {
			t.Errorf("got %d", s)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no message")
	}
	r := b.read(dead, 1)[0]
	if h := r.Headers[len(r.Headers)-1]; !strings.Contains(string(h.Value), "google.protobuf.Duration") {
		t.Errorf("why = %s", h.Value)
	}
}

func TestATombstoneIsToldApartFromAnEmptyMessage(t *testing.T) {
	b := newBus(t)
	topic := b.topic("", 1)
	if err := b.cl.ProduceSync(context.Background(), &Record{Topic: topic, Value: nil}, &Record{Topic: topic, Value: []byte{}}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan bool, 2)
	c := b.consumer(context.Background(), ConsumerOptions{})
	Handle(c, topic, func(ctx context.Context, _ *durationpb.Duration) error {
		r, _ := RecordFrom(ctx)
		gone <- r.Value == nil
		return nil
	})
	b.run(context.Background(), c)
	if first, second := <-gone, <-gone; !first || second {
		t.Errorf("tombstone %v, empty message %v", first, second)
	}
}

func TestARunStoppedBeforeItLooksUpItsTopicsLogsNothing(t *testing.T) {
	b := newBus(t)
	var log logs
	ctx, cancel := context.WithCancel(log.into(context.Background()))
	c := b.consumer(ctx, ConsumerOptions{})
	HandleRecord(c, "t", func(context.Context, *Record) error { return nil })
	cancel()
	if err := c.Run(ctx); err != nil || log.String() != "" {
		t.Errorf("%v\n%s", err, log.String())
	}
}

func TestAPartitionThatRetriesHoldsUpNoOther(t *testing.T) {
	b := newBus(t)
	topic := b.topic("", 2)
	b.send(topic, 0, "stuck", "behind")
	b.send(topic, 1, numbers(0, 20)...)
	var got seen
	c := b.consumer(context.Background(), ConsumerOptions{Concurrency: 1, Backoff: func(int) time.Duration { return time.Hour }})
	HandleRecord(c, topic, func(_ context.Context, r *Record) error {
		if string(r.Value) == "stuck" {
			return errors.New("no")
		}
		got.add(r)
		return nil
	})
	stop := b.run(context.Background(), c)
	eventually(t, "the other partition", func() bool { return len(got.of(1)) == 20 })
	start := time.Now()
	stop()
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a wait between attempts held Run for %v", took)
	}
	if len(got.of(0)) != 0 || b.committed(topic, 0) > 0 {
		t.Errorf("ran %v past a record that never succeeded, committed %d", got.of(0), b.committed(topic, 0))
	}
}

func TestStoppingLetsTheRunningRecordFinishAndLeavesTheRest(t *testing.T) {
	b := newBus(t)
	topic := b.topic("", 1)
	b.send(topic, 0, numbers(0, 10)...)
	entered := make(chan struct{}, 10)
	c := b.consumer(context.Background(), ConsumerOptions{Grace: 10 * time.Second})
	HandleRecord(c, topic, func(ctx context.Context, r *Record) error {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(700 * time.Millisecond):
			return nil
		}
	})
	stop := b.run(context.Background(), c)
	<-entered
	stop()
	if at := b.committed(topic, 0); at != 1 || len(entered) != 0 {
		t.Errorf("committed %d after %d more handlers, want 1 and none", at, len(entered))
	}
}

func TestAHandlerPastItsGraceIsCancelledAndItsRecordComesBack(t *testing.T) {
	b := newBus(t)
	topic := b.topic("", 1)
	b.send(topic, 0, "long")
	entered := make(chan struct{})
	c := b.consumer(context.Background(), ConsumerOptions{Grace: 200 * time.Millisecond, MaxAttempts: 1})
	HandleRecord(c, topic, func(ctx context.Context, _ *Record) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	})
	stop := b.run(context.Background(), c)
	<-entered
	start := time.Now()
	stop()
	if took := time.Since(start); took >= cancelWait {
		t.Errorf("stopping took %v with a Grace of 200ms", took)
	}
	var got seen
	again := b.consumer(context.Background(), ConsumerOptions{})
	HandleRecord(again, topic, func(_ context.Context, r *Record) error { got.add(r); return nil })
	b.run(context.Background(), again)
	eventually(t, "the cancelled record again", func() bool { return len(got.of(0)) == 1 })
}

func TestAMemberTheGroupDroppedCancelsItsHandlersAndStartsOver(t *testing.T) {
	b := newBus(t)
	topic := b.topic("", 1)
	b.send(topic, 0, "one")
	entered := make(chan struct{}, 2)
	var tries atomic.Int32
	var log logs
	ctx := log.into(context.Background())
	c := b.consumer(ctx, ConsumerOptions{Timeout: time.Hour, Grace: time.Hour})
	HandleRecord(c, topic, func(ctx context.Context, _ *Record) error {
		entered <- struct{}{}
		if tries.Add(1) == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	b.run(ctx, c)
	<-entered
	member, _ := c.cl.GroupMetadata()
	req := kmsg.NewPtrLeaveGroupRequest()
	req.Group = b.name
	m := kmsg.NewLeaveGroupRequestMember()
	m.MemberID = member
	req.Members = append(req.Members, m)
	if _, err := req.RequestWith(context.Background(), b.cl); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the record again", func() bool { return tries.Load() == 2 })
	if !strings.Contains(log.String(), "out of its group") {
		t.Errorf("the log says nothing about the group:\n%s", log.String())
	}
}

func TestAPartitionThatWasReleasedMarksNothingAndIsNotLeftPaused(t *testing.T) {
	b := newBus(t)
	c := b.consumer(context.Background(), ConsumerOptions{})
	defer c.Close()
	entered := make(chan struct{})
	HandleRecord(c, "t", func(ctx context.Context, _ *Record) error { close(entered); <-ctx.Done(); return ctx.Err() })
	rs := make([]*Record, queueLimit+1)
	for i := range rs {
		rs[i] = &Record{Topic: "t", Offset: int64(i)}
	}
	p := c.partition(context.Background(), "t", 0)
	p.push(rs, int64(len(rs)))
	<-entered
	if len(c.cl.PauseFetchPartitions(nil)["t"]) != 1 {
		t.Fatal("a full queue did not pause its partition")
	}
	c.release(c.held(nil), 0)
	p.mark(rs[0])
	p.push(rs, 1)
	if m := c.cl.MarkedOffsets(); len(m) > 0 {
		t.Errorf("marked %v for a partition someone else has", m)
	}
	if paused := c.cl.PauseFetchPartitions(nil); len(paused["t"]) > 0 {
		t.Errorf("left %v paused", paused)
	}
	if p.idle != nil || c.partition(context.Background(), "t", 0) == p {
		t.Error("a released partition was used again")
	}
}

func TestARebalanceNeverRunsAPartitionInTwoPlaces(t *testing.T) {
	b := newBus(t)
	const parts, each = 6, 60
	topic := b.topic("", parts)
	for p := range int32(parts) {
		b.send(topic, p, numbers(0, each)...)
	}
	var got seen
	var busy [parts]atomic.Int32
	var ran [3]atomic.Int32
	start := func(who int) func() {
		c := b.consumer(context.Background(), ConsumerOptions{Concurrency: parts})
		HandleRecord(c, topic, func(_ context.Context, r *Record) error {
			if busy[r.Partition].Add(1) != 1 {
				t.Errorf("partition %d runs in two places", r.Partition)
			}
			time.Sleep(50 * time.Millisecond)
			got.add(r)
			ran[who].Add(1)
			busy[r.Partition].Add(-1)
			return nil
		})
		return b.run(context.Background(), c)
	}
	start(0)
	eventually(t, "the first at work", func() bool { return ran[0].Load() > 0 })
	leave := start(1)
	eventually(t, "the second at work", func() bool { return ran[1].Load() > 5 })
	start(2)
	leave()
	total := func() (n int) {
		for p := range int32(parts) {
			n += len(got.of(p))
		}
		return n
	}
	eventually(t, "every record", func() bool { return total() >= parts*each })
	for p := range int32(parts) {
		if !slices.Equal(got.of(p), numbers(0, each)) {
			t.Errorf("partition %d ran %v", p, got.of(p))
		}
	}
}

func TestAMissingTopicIsNamedAndAMissingDeadLetterHoldsThePartition(t *testing.T) {
	b := newBus(t)
	var log logs
	topic := b.topic("", 1)
	b.send(topic, 0, "bad", "good")
	var got seen
	c := b.consumer(log.into(context.Background()), ConsumerOptions{DeadLetter: b.name + "-dlq", MaxAttempts: 1, Backoff: func(int) time.Duration { return 200 * time.Millisecond }},
		kgo.MetadataMinAge(100*time.Millisecond))
	HandleRecord(c, topic, func(_ context.Context, r *Record) error {
		if string(r.Value) == "bad" {
			return errors.New("no")
		}
		got.add(r)
		return nil
	})
	HandleRecord(c, b.name+"-typo", func(context.Context, *Record) error { return nil })
	b.run(log.into(context.Background()), c)
	eventually(t, "the refused dead letter", func() bool { return strings.Contains(log.String(), "its partition waits") })
	for _, name := range []string{"-typo", "-dlq"} {
		if !strings.Contains(log.String(), "cannot be used\" group="+b.name+" topic="+b.name+name) {
			t.Errorf("%s was not named:\n%s", name, log.String())
		}
	}
	if len(got.of(0)) != 0 || b.committed(topic, 0) > 0 {
		t.Fatal("went past a record that is in no dead letter topic")
	}
	b.topic("-dlq", 1)
	eventually(t, "the next record", func() bool { return len(got.of(0)) == 1 })
	if r := b.read(b.name+"-dlq", 1)[0]; string(r.Value) != "bad" {
		t.Errorf("dead letter %q", r.Value)
	}
}

type calls struct {
	mu  sync.Mutex
	got []string
}

func (c *calls) Start(ctx context.Context, transport string, call kernel.Call) (context.Context, func(error)) {
	return ctx, func(err error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.got = append(c.got, fmt.Sprint(transport, " ", call.Procedure, " ", call.Header.Get("traceparent"), " ", err))
	}
}

type meter struct {
	mu   sync.Mutex
	last map[string]int64
}

func (m *meter) Add(_ context.Context, name string, n int64, labels ...observe.Label) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last[name+fmt.Sprint(labels)] += n
}

func (m *meter) Set(_ context.Context, name string, n int64, labels ...observe.Label) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last[name+fmt.Sprint(labels)] = n
}

func (m *meter) get(name string, labels ...observe.Label) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last[name+fmt.Sprint(labels)]
}

func TestAttemptsAreObservedAndLagIsMeasured(t *testing.T) {
	b := newBus(t)
	topic := b.topic("", 1)
	b.send(topic, 0, "a", "b", "c", "d")
	var log logs
	m := &meter{last: map[string]int64{}}
	ctx := observe.WithMetrics(log.into(context.Background()), m)
	o := &calls{}
	entered, release := make(chan struct{}), make(chan struct{})
	c := b.consumer(ctx, ConsumerOptions{Observer: o, MaxAttempts: 1})
	HandleRecord(c, topic, func(_ context.Context, r *Record) error {
		switch string(r.Value) {
		case "a":
			return errors.New("no")
		case "c":
			close(entered)
			<-release
		}
		return nil
	})
	stop := b.run(ctx, c)
	<-entered
	group, name := observe.Label{Key: "group", Value: b.name}, observe.Label{Key: "topic", Value: topic}
	lag := func() int64 {
		return m.get("scorix.kafka.lag", group, name, observe.Label{Key: "partition", Value: "0"})
	}
	if lag() != 2 || m.get("scorix.kafka.discarded", group, name) != 1 || !strings.Contains(log.String(), "given up and discarded") {
		t.Errorf("lag %d, metrics %v\n%s", lag(), m.last, log.String())
	}
	close(release)
	eventually(t, "no lag", func() bool { return lag() == 0 })
	stop()
	want := []string{"kafka " + topic + " tp-a no", "kafka " + topic + " tp-b <nil>", "kafka " + topic + " tp-c <nil>", "kafka " + topic + " tp-d <nil>"}
	if !slices.Equal(o.got, want) {
		t.Errorf("observed %q", o.got)
	}
}

func TestRunNeedsATopicAndRunsOnce(t *testing.T) {
	b := newBus(t)
	c := b.consumer(context.Background(), ConsumerOptions{})
	if err := c.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "Handle first") {
		t.Errorf("without a topic: %v", err)
	}
	if err := c.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "runs once") {
		t.Errorf("a second time: %v", err)
	}
	_, err := NewConsumer(context.Background(), b.cfg, "", ConsumerOptions{Group: "g", Discard: true}, kgo.ConsumeTopics("x"))
	if err == nil || !strings.Contains(err.Error(), "come from Handle") {
		t.Errorf("with a topic option: %v", err)
	}
}
