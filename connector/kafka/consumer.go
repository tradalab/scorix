package kafka

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

const (
	pollSize   = 500
	queueLimit = 500
	cancelWait = 5 * time.Second
	commitWait = 10 * time.Second
	errorSize  = 1 << 10
)

// ConsumerOptions need Group, and either DeadLetter or Discard; the rest has defaults.
type ConsumerOptions struct {
	Group string
	// DeadLetter is the topic that takes a record its handler gave up on, with scorix-dlq-* headers saying where it
	// came from and why. It must exist, or its partition waits. Discard drops such a record with a log line instead.
	DeadLetter string
	Discard    bool
	// Concurrency is how many handlers run at once over all partitions; zero means 8. One partition runs one.
	Concurrency int
	// MaxAttempts is how often a record is tried before it is given up; zero means 5. A restart counts from one again.
	MaxAttempts int
	// Backoff is the wait after attempt n; nil means 1s doubling up to 30s. The records behind it in its partition wait.
	Backoff func(n int) time.Duration
	// Timeout bounds one attempt; zero means 30s.
	Timeout time.Duration
	// Grace is how long a running handler may finish when its partition moves away or Run stops, before its context
	// is cancelled; zero means 20s.
	Grace time.Duration
	// Observer sees each attempt as a call of transport "kafka" whose procedure is the topic.
	Observer kernel.Observer
}

// Consumer runs a handler per topic, one record at a time and in order within a partition. It commits a record
// after its handler succeeded, so a crash or a rebalance may run one again: handlers must be idempotent.
type Consumer struct {
	cl       *Client
	opt      ConsumerOptions
	wait     time.Duration
	slots    chan struct{}
	mu       sync.Mutex
	started  bool
	handlers map[string]func(context.Context, *Record) error
	parts    map[place]*partition
}

type place struct {
	topic     string
	partition int32
}

// NewConsumer connects as Open does and joins Group once Run starts. A group without a commit starts at the oldest
// record; pass kgo.ConsumeResetOffset in opts to change that.
func NewConsumer(ctx context.Context, cfg Config, pass string, opt ConsumerOptions, opts ...Opt) (*Consumer, error) {
	switch {
	case opt.Group == "":
		return nil, errors.New("kafka: ConsumerOptions.Group is required")
	case (opt.DeadLetter == "") != opt.Discard:
		return nil, errors.New("kafka: set one of ConsumerOptions.DeadLetter and Discard, to say where a record goes when its handler gives up")
	}
	if opt.Concurrency <= 0 {
		opt.Concurrency = 8
	}
	if opt.MaxAttempts <= 0 {
		opt.MaxAttempts = 5
	}
	if opt.Backoff == nil {
		opt.Backoff = backoff
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 30 * time.Second
	}
	if opt.Grace <= 0 {
		opt.Grace = 20 * time.Second
	}
	c := &Consumer{
		opt: opt, wait: cfg.Timeout, slots: make(chan struct{}, opt.Concurrency),
		handlers: map[string]func(context.Context, *Record) error{}, parts: map[place]*partition{},
	}
	all := append([]Opt{kgo.WithLogger(clientLog{ctx})}, opts...)
	cl, err := Open(ctx, cfg, pass, append(all,
		kgo.ConsumerGroup(opt.Group),
		kgo.AutoCommitMarks(),
		kgo.BlockRebalanceOnPoll(),
		kgo.RebalanceTimeout(opt.Grace+cancelWait+commitWait+30*time.Second),
		kgo.OnPartitionsRevoked(func(ctx context.Context, cl *Client, gone map[string][]int32) {
			c.release(c.held(gone), c.opt.Grace)
			c.commit(ctx, cl)
		}),
		kgo.OnPartitionsLost(func(_ context.Context, _ *Client, gone map[string][]int32) { c.release(c.held(gone), 0) }),
	)...)
	if err != nil {
		return nil, err
	}
	if topics := cl.GetConsumeTopics(); len(topics) > 0 {
		cl.Close()
		return nil, fmt.Errorf("kafka: the topics of a Consumer come from Handle, not from an option (%s)", strings.Join(topics, ", "))
	}
	c.cl = cl
	return c, nil
}

func backoff(n int) time.Duration { return min(time.Second<<min(n-1, 5), 30*time.Second) }

// Handle runs fn for every record of topic, whose value is a binary T; a value that is not one is given up at once.
// A tombstone, whose value is nil, reads as an empty T; RecordFrom tells the two apart.
// It panics when topic is handled twice, is the DeadLetter, or Run has started.
func Handle[T any, P interface {
	*T
	proto.Message
}](c *Consumer, topic string, fn func(ctx context.Context, msg *T) error) {
	HandleRecord(c, topic, func(ctx context.Context, r *Record) error {
		msg := new(T)
		if err := proto.Unmarshal(r.Value, P(msg)); err != nil {
			return Permanent(fmt.Errorf("kafka: the value is not a %s: %w", P(msg).ProtoReflect().Descriptor().FullName(), err))
		}
		return fn(ctx, msg)
	})
}

// HandleRecord is Handle for a topic of any other encoding.
func HandleRecord(c *Consumer, topic string, fn func(ctx context.Context, r *Record) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.started:
		panic("kafka: topic " + topic + " is handled after Run started")
	case topic == c.opt.DeadLetter:
		panic("kafka: topic " + topic + " is the DeadLetter of its own consumer, so a record would circle")
	case c.handlers[topic] != nil:
		panic("kafka: topic " + topic + " is handled twice")
	}
	c.handlers[topic] = fn
}

type recordKey struct{}

// RecordFrom is the record a handler was called for: its key, headers, partition and offset.
func RecordFrom(ctx context.Context) (*Record, bool) {
	r, ok := ctx.Value(recordKey{}).(*Record)
	return r, ok
}

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }
func (permanent) Permanent() bool { return true }

// Permanent marks err as one a retry cannot fix, so the record is given up at once; nil stays nil. An error of
// worker.Permanent counts too.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

func isPermanent(err error) bool {
	p, ok := errors.AsType[interface {
		error
		Permanent() bool
	}](err)
	return ok && p.Permanent()
}

// Close leaves without waiting for a handler; only a Consumer that never got to Run needs it.
func (c *Consumer) Close() { c.cl.CloseAllowingRebalance() }

// Run consumes until ctx ends, then lets running handlers finish within Grace, commits, leaves the group and closes
// the connection. It returns nil then, and an error at once when no topic is handled or it ran before.
func (c *Consumer) Run(ctx context.Context) error {
	c.mu.Lock()
	topics := slices.Sorted(maps.Keys(c.handlers))
	again := c.started
	c.started = true
	c.mu.Unlock()
	if again {
		return errors.New("kafka: a Consumer runs once")
	}
	defer c.Close()
	if len(topics) == 0 {
		return errors.New("kafka: Run needs a topic; call Handle first")
	}
	c.lookFor(ctx, topics)
	c.cl.AddConsumeTopics(topics...)
	base := context.WithoutCancel(ctx)
	for ctx.Err() == nil {
		got := c.cl.PollRecords(ctx, pollSize)
		if got.IsClientClosed() {
			break
		}
		got.EachPartition(func(p kgo.FetchTopicPartition) {
			if len(p.Records) > 0 {
				c.partition(base, p.Topic, p.Partition).push(p.Records, p.HighWatermark)
			}
		})
		c.cl.AllowRebalance()
		failed := false
		got.EachError(func(topic string, partition int32, err error) {
			if ctx.Err() != nil {
				return
			}
			failed = true
			if topic == "" {
				observe.Log(ctx).Error("kafka: the consumer is out of its group and joins again", "group", c.opt.Group, "error", err.Error())
			} else {
				observe.Log(ctx).Error("kafka: a partition cannot be read", "group", c.opt.Group, "topic", topic, "partition", partition, "error", err.Error())
			}
		})
		if failed && got.NumRecords() == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	c.release(c.held(nil), c.opt.Grace)
	return nil
}

func (c *Consumer) lookFor(ctx context.Context, topics []string) {
	if c.opt.DeadLetter != "" {
		topics = append(slices.Clone(topics), c.opt.DeadLetter)
	}
	req := kmsg.NewPtrMetadataRequest()
	for _, topic := range topics {
		t := kmsg.NewMetadataRequestTopic()
		t.Topic = &topic
		req.Topics = append(req.Topics, t)
	}
	ask, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()
	res, err := req.RequestWith(ask, c.cl)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		observe.Log(ctx).Warn("kafka: the topics could not be looked up", "group", c.opt.Group, "error", err.Error())
		return
	}
	for _, t := range res.Topics {
		if err := kerr.ErrorForCode(t.ErrorCode); err != nil && t.Topic != nil {
			observe.Log(ctx).Error("kafka: a topic of this consumer cannot be used", "group", c.opt.Group, "topic", *t.Topic, "error", err.Error())
		}
	}
}

func (c *Consumer) commit(ctx context.Context, cl *Client) {
	ctx, cancel := context.WithTimeout(ctx, commitWait)
	defer cancel()
	if err := cl.CommitMarkedOffsets(ctx); err != nil {
		observe.Log(ctx).Warn("kafka: offsets were not committed, so their records run again", "group", c.opt.Group, "error", err.Error())
	}
}

func (c *Consumer) partition(base context.Context, topic string, n int32) *partition {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := place{topic, n}
	p := c.parts[at]
	if p == nil {
		p = &partition{c: c, place: at, run: c.handlers[topic], halt: make(chan struct{})}
		p.ctx, p.cancel = context.WithCancel(base)
		c.parts[at] = p
	}
	return p
}

func (c *Consumer) held(gone map[string][]int32) []*partition {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gone == nil {
		return slices.Collect(maps.Values(c.parts))
	}
	var ps []*partition
	for topic, ns := range gone {
		for _, n := range ns {
			if p := c.parts[place{topic, n}]; p != nil {
				ps = append(ps, p)
			}
		}
	}
	return ps
}

func (c *Consumer) release(ps []*partition, grace time.Duration) {
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Go(func() { p.stop(grace) })
	}
	wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range ps {
		if c.parts[p.place] == p {
			delete(c.parts, p.place)
		}
	}
}

type partition struct {
	c *Consumer
	place
	run    func(context.Context, *Record) error
	ctx    context.Context
	cancel context.CancelFunc
	halt   chan struct{}

	mu       sync.Mutex
	queue    []*Record
	end      int64
	idle     chan struct{}
	paused   bool
	halted   bool
	released bool
}

func (p *partition) id() map[string][]int32 { return map[string][]int32{p.topic: {p.partition}} }

func (p *partition) push(rs []*Record, end int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.halted {
		return
	}
	p.queue, p.end = append(p.queue, rs...), end
	p.lag(end - p.queue[0].Offset)
	if len(p.queue) >= queueLimit && !p.paused {
		p.paused = true
		p.c.cl.PauseFetchPartitions(p.id())
	}
	if p.idle == nil {
		p.idle = make(chan struct{})
		go p.drain(p.idle)
	}
}

func (p *partition) next() *Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.halted || len(p.queue) == 0 {
		p.idle = nil
		return nil
	}
	r := p.queue[0]
	p.queue[0] = nil
	p.queue = p.queue[1:]
	if p.paused && len(p.queue) <= queueLimit/2 {
		p.paused = false
		p.c.cl.ResumeFetchPartitions(p.id())
	}
	return r
}

func (p *partition) drain(idle chan struct{}) {
	defer close(idle)
	for r := p.next(); r != nil; r = p.next() {
		if p.settle(r) {
			p.mark(r)
		}
	}
}

func (p *partition) mark(r *Record) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.released {
		p.c.cl.MarkCommitRecords(r)
		p.lag(p.end - r.Offset - 1)
	}
}

func (p *partition) lag(n int64) {
	observe.Gauge(p.ctx, "scorix.kafka.lag", max(n, 0), observe.Label{Key: "group", Value: p.c.opt.Group},
		observe.Label{Key: "topic", Value: p.topic}, observe.Label{Key: "partition", Value: strconv.Itoa(int(p.partition))})
}

func (p *partition) stop(grace time.Duration) {
	p.mu.Lock()
	if !p.halted {
		p.halted = true
		close(p.halt)
	}
	idle := p.idle
	p.mu.Unlock()
	if idle != nil && !within(idle, grace) {
		p.cancel()
		if !within(idle, cancelWait) {
			observe.Log(p.ctx).Error("kafka: a handler ignored its cancelled context and was left behind", "group", p.c.opt.Group, "topic", p.topic, "partition", p.partition)
		}
	}
	p.cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.released {
		p.released = true
		p.lag(0)
	}
	if p.paused {
		p.paused = false
		p.c.cl.ResumeFetchPartitions(p.id())
	}
}

func within(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

func (p *partition) settle(r *Record) bool {
	for n := 1; ; n++ {
		select {
		case <-p.halt:
			return false
		case p.c.slots <- struct{}{}:
		}
		err := p.attempt(r)
		<-p.c.slots
		if err == nil {
			return true
		}
		if p.stopping() {
			return false
		}
		if isPermanent(err) || n >= p.c.opt.MaxAttempts {
			return p.giveUp(r, n, err)
		}
		p.log(r).Warn("kafka: a record failed and is tried again", "attempt", n, "error", err.Error())
		if !p.sleep(n) {
			return false
		}
	}
}

func (p *partition) stopping() bool {
	select {
	case <-p.halt:
		return true
	default:
		return false
	}
}

func (p *partition) sleep(n int) bool {
	select {
	case <-p.halt:
		return false
	case <-time.After(p.c.opt.Backoff(n)):
		return true
	}
}

func (p *partition) attempt(r *Record) (err error) {
	h := http.Header{}
	for _, kv := range r.Headers {
		h.Add(kv.Key, string(kv.Value))
	}
	ctx, done := kernel.Observe(context.WithValue(p.ctx, recordKey{}, r), p.c.opt.Observer, "kafka", kernel.Call{Procedure: r.Topic, Header: h})
	defer func() { done(err) }()
	ctx, cancel := context.WithTimeout(ctx, p.c.opt.Timeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("kafka: the handler of %s panicked: %v\n%s", r.Topic, v, debug.Stack())
		}
	}()
	return p.run(ctx, r)
}

func (p *partition) giveUp(r *Record, attempts int, cause error) bool {
	count := func(name string) {
		observe.Count(p.ctx, name, observe.Label{Key: "group", Value: p.c.opt.Group}, observe.Label{Key: "topic", Value: p.topic})
	}
	if p.c.opt.Discard {
		p.log(r).Error("kafka: a record was given up and discarded", "attempts", attempts, "error", cause.Error())
		count("scorix.kafka.discarded")
		return true
	}
	why := cause.Error()
	why = strings.ToValidUTF8(why[:min(len(why), errorSize)], "")
	from := func(key, value string) kgo.RecordHeader {
		return kgo.RecordHeader{Key: "scorix-dlq-" + key, Value: []byte(value)}
	}
	for n := 1; ; n++ {
		ctx, cancel := context.WithTimeout(p.ctx, p.c.opt.Timeout)
		err := p.c.cl.ProduceSync(ctx, &Record{Topic: p.c.opt.DeadLetter, Key: r.Key, Value: r.Value, Headers: append(slices.Clone(r.Headers),
			from("group", p.c.opt.Group), from("topic", r.Topic), from("partition", strconv.Itoa(int(r.Partition))),
			from("offset", strconv.FormatInt(r.Offset, 10)), from("attempts", strconv.Itoa(attempts)), from("error", why),
		)}).FirstErr()
		cancel()
		if err == nil {
			p.log(r).Error("kafka: a record was given up", "attempts", attempts, "dead_letter", p.c.opt.DeadLetter, "error", cause.Error())
			count("scorix.kafka.dead_letters")
			return true
		}
		p.log(r).Error("kafka: the dead letter topic refused a record, so its partition waits", "dead_letter", p.c.opt.DeadLetter, "error", err.Error())
		if !p.sleep(n) {
			return false
		}
	}
}
