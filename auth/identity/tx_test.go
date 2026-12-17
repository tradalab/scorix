package identity_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

type fakeTx struct{ committed, rolledBack atomic.Bool }

func (f *fakeTx) Commit() error   { f.committed.Store(true); return nil }
func (f *fakeTx) Rollback() error { f.rolledBack.Store(true); return nil }

func serializeOnce(t *testing.T, s *identity.ProcessSerializer, key string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = s.Serialize(context.Background(), key, func(context.Context) error { return nil })
		close(done)
	}()
	return done
}

func TestAPanicInsideAUnitRollsItBackAndPanicsOn(t *testing.T) {
	s := &identity.ProcessSerializer{}
	tx := &fakeTx{}
	var after atomic.Bool
	got := func() (r any) {
		defer func() { r = recover() }()
		_ = func() (err error) {
			ctx, end := identity.Atomic(context.Background())
			defer end(&err)
			if _, err := identity.TxFor(ctx, "owner", func(context.Context) (identity.Tx, error) { return tx, nil }); err != nil {
				return err
			}
			identity.AfterCommit(ctx, func(context.Context) { after.Store(true) })
			return s.Serialize(ctx, "admins", func(context.Context) error { panic("boom") })
		}()
		return nil
	}()
	if got != "boom" {
		t.Fatalf("the panic that reached the caller: %v, want boom", got)
	}
	if tx.committed.Load() || !tx.rolledBack.Load() {
		t.Fatalf("after a panic: committed %v, rolled back %v; want only a rollback", tx.committed.Load(), tx.rolledBack.Load())
	}
	if after.Load() {
		t.Fatal("an after-commit callback ran for a unit that panicked")
	}
	select {
	case <-serializeOnce(t, s, "admins"):
	case <-time.After(5 * time.Second):
		t.Fatal("the lock the panicking unit held was never released")
	}
}

func TestTheSerializerLockIsHeldUntilTheUnitEnds(t *testing.T) {
	s := &identity.ProcessSerializer{}
	tx := &fakeTx{}
	ctx, end := identity.Atomic(context.Background())
	if _, err := identity.TxFor(ctx, "owner", func(context.Context) (identity.Tx, error) { return tx, nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Serialize(ctx, "admins", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	second := serializeOnce(t, s, "admins")
	select {
	case <-second:
		t.Fatal("a second change ran after the first one's check returned but before its unit committed")
	case <-time.After(100 * time.Millisecond):
	}
	var err error
	end(&err)
	if err != nil || !tx.committed.Load() {
		t.Fatalf("the first unit: %v, committed %v", err, tx.committed.Load())
	}
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("the second change still waits after the first unit ended")
	}
}
