package sqlstore

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/observe"
)

// BusChannel is the Postgres NOTIFY channel PGBus speaks on.
const BusChannel = "scorix_invalidate"

const busRetry = time.Second

// PGBus is an identity.Bus over Postgres LISTEN/NOTIFY, holding one pooled connection of db
// for listening. After a dropped connection it delivers identity.InvalidateAll, since messages
// may have been missed. While it listens, Rekey refuses to run.
type PGBus struct {
	db     *sqlx.DB
	cancel context.CancelFunc
	done   chan struct{}

	mu   sync.RWMutex
	next int
	subs map[int]func(kind, id string)
}

var _ identity.Bus = (*PGBus)(nil)

type busMessage struct {
	Kind string `json:"k"`
	ID   string `json:"i,omitempty"`
}

// NewPGBus starts listening on db, a Postgres database opened with pgx, and returns once it listens or ctx ends.
func NewPGBus(ctx context.Context, db *sqlx.DB) (*PGBus, error) {
	if !isPostgres(db) {
		return nil, fmt.Errorf("sqlstore: the invalidation bus needs the pgx driver, not %q", db.DriverName())
	}
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b := &PGBus{db: db, cancel: cancel, done: make(chan struct{}), subs: map[int]func(kind, id string){}}
	ready := make(chan error, 1)
	go b.listen(run, ready)
	select {
	case err := <-ready:
		if err != nil {
			b.Close()
			return nil, err
		}
		return b, nil
	case <-ctx.Done():
		b.Close()
		return nil, ctx.Err()
	}
}

func (b *PGBus) Publish(ctx context.Context, kind, id string) error {
	payload, err := json.Marshal(busMessage{Kind: kind, ID: id})
	if err != nil {
		return err
	}
	_, err = onDB(ctx, b.db).ExecContext(ctx, `SELECT pg_notify($1, $2)`, BusChannel, string(payload))
	return err
}

func (b *PGBus) Subscribe(fn func(kind, id string)) (stop func()) {
	b.mu.Lock()
	n := b.next
	b.next++
	b.subs[n] = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.subs, n)
		b.mu.Unlock()
	}
}

// Close stops listening and gives the connection back.
func (b *PGBus) Close() {
	b.cancel()
	<-b.done
}

func (b *PGBus) deliver(kind, id string) {
	b.mu.RLock()
	fns := make([]func(kind, id string), 0, len(b.subs))
	for _, fn := range b.subs {
		fns = append(fns, fn)
	}
	b.mu.RUnlock()
	for _, fn := range fns {
		fn(kind, id)
	}
}

func (b *PGBus) listen(ctx context.Context, ready chan<- error) {
	defer close(b.done)
	first := true
	for ctx.Err() == nil {
		err := b.session(ctx, func(err error) {
			if first {
				first = false
				ready <- err
				return
			}
			if err == nil {
				b.deliver(identity.InvalidateAll, "")
			}
		})
		if ctx.Err() != nil {
			return
		}
		observe.Log(ctx).Warn("sqlstore: the invalidation bus lost its connection", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(busRetry):
		}
	}
	if first {
		ready <- ctx.Err()
	}
}

func (b *PGBus) session(ctx context.Context, listening func(error)) error {
	conn, err := b.db.Conn(ctx)
	if err != nil {
		listening(err)
		return err
	}
	defer func() { _ = conn.Close() }()
	var lost error
	_ = conn.Raw(func(dc any) error {
		sc, ok := dc.(*stdlib.Conn)
		if !ok {
			lost = fmt.Errorf("sqlstore: the pgx driver gave a %T", dc)
			listening(lost)
			return driver.ErrBadConn
		}
		pc := sc.Conn()
		if _, err := pc.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, servingKey); err != nil {
			lost = err
			listening(err)
			return driver.ErrBadConn
		}
		if _, err := pc.Exec(ctx, `LISTEN `+BusChannel); err != nil {
			lost = err
			listening(err)
			return driver.ErrBadConn
		}
		listening(nil)
		for {
			n, err := pc.WaitForNotification(ctx)
			if err != nil {
				lost = err
				return driver.ErrBadConn
			}
			var m busMessage
			if json.Unmarshal([]byte(n.Payload), &m) != nil || m.Kind == "" {
				continue
			}
			b.deliver(m.Kind, m.ID)
		}
	})
	if lost == nil {
		lost = errors.New("sqlstore: the listening connection ended")
	}
	return lost
}
