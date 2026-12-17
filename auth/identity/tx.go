package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/tradalab/scorix/kernel"
)

// Tx is a database transaction a store opened for a unit of work.
type Tx interface {
	Commit() error
	Rollback() error
}

type unitKey struct{}

type unit struct {
	mu    sync.Mutex
	owner any
	tx    Tx
	err   error
	after []func(context.Context)
	held  []func()
	marks map[any]bool
	done  bool
}

func unitOf(ctx context.Context) *unit {
	u, _ := ctx.Value(unitKey{}).(*unit)
	return u
}

// Atomic starts a unit of work on ctx, or joins the one ctx already carries; sqlstore stores write
// through one transaction, opened on first use. end, run as `defer end(&err)`, commits when *err is
// nil and nothing in the unit failed, else rolls back and sets *err; a panic rolls back and goes on.
func Atomic(ctx context.Context) (context.Context, func(err *error)) {
	if unitOf(ctx) != nil {
		return ctx, func(*error) {}
	}
	u := &unit{}
	outer := ctx
	inner := context.WithValue(ctx, unitKey{}, u)
	inner = kernel.WithCommit(inner, func(fn func(context.Context)) { AfterCommit(inner, fn) })
	return inner, func(err *error) {
		if r := recover(); r != nil {
			_ = u.end(outer, fmt.Errorf("identity: the unit of work panicked: %v", r))
			panic(r)
		}
		*err = u.end(outer, *err)
	}
}

func (u *unit) end(ctx context.Context, err error) error {
	u.mu.Lock()
	u.done = true
	tx, after, held := u.tx, u.after, u.held
	if err == nil {
		err = u.err
	}
	u.mu.Unlock()
	committed, err := finish(tx, err)
	for _, release := range slices.Backward(held) {
		release()
	}
	if !committed {
		return err
	}
	for _, fn := range after {
		fn(ctx)
	}
	return err
}

func finish(tx Tx, err error) (bool, error) {
	switch {
	case tx == nil:
		return true, err
	case err != nil:
		return false, errors.Join(err, ignoreDone(tx.Rollback()))
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, cerr
	}
	return true, nil
}

func ignoreDone(err error) error {
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}

// TxFor is the transaction of the unit ctx carries for owner, begun by begin on first use. It
// is nil outside a unit, after the unit ended, or when the unit's transaction is another owner's.
func TxFor(ctx context.Context, owner any, begin func(context.Context) (Tx, error)) (Tx, error) {
	u := unitOf(ctx)
	if u == nil {
		return nil, nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case u.done:
		return nil, nil
	case u.tx != nil && u.owner == owner:
		return u.tx, nil
	case u.tx != nil:
		return nil, nil
	}
	tx, err := begin(ctx)
	if err != nil {
		return nil, err
	}
	u.owner, u.tx = owner, tx
	return tx, nil
}

// AfterCommit runs fn once the unit ctx carries has committed, or at once outside a unit. A unit
// that rolls back a transaction drops fn; one that opened none runs fn even when it failed, as
// nothing it wrote was undone.
func AfterCommit(ctx context.Context, fn func(context.Context)) {
	if u := unitOf(ctx); u != nil {
		u.mu.Lock()
		if !u.done {
			u.after = append(u.after, fn)
			u.mu.Unlock()
			return
		}
		u.mu.Unlock()
	}
	fn(ctx)
}

// Abort makes the unit ctx carries roll back with err when it ends; outside a unit it does
// nothing and reports false.
func Abort(ctx context.Context, err error) bool {
	u := unitOf(ctx)
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done {
		return false
	}
	u.err = errors.Join(u.err, err)
	return true
}

func (u *unit) holds(mark any) bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.done && u.marks[mark]
}

func (u *unit) keep(mark any, release func()) bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done {
		return false
	}
	if u.marks == nil {
		u.marks = map[any]bool{}
	}
	u.marks[mark] = true
	u.held = append(u.held, release)
	return true
}
