package authz

import (
	"context"
	"errors"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestAnUnknownModeIsRefusedNotTreatedAsPermissive(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New took Mode \"enforce\"")
		}
	}()
	New(&fakeEngine{}, Options{Mode: "enforce"})
}

func TestTheSuperuserHoldsEveryPermissionOnAnEngineThatCannotEnumerate(t *testing.T) {
	a := New(&fakeEngine{}, Options{Superuser: "root", Subject: rolesOf(map[string][]string{"ana": {"root"}})})
	held, known := a.Permissions(context.Background(), ana, []string{"b", "a"})
	if !known || len(held) != 2 {
		t.Fatalf("superuser holds %v, known %v", held, known)
	}
}

func TestAllowManyFailsWhenTheSubjectCannotBeReadInEnforcingMode(t *testing.T) {
	broken := func(context.Context, kernel.Principal) (map[string]any, error) { return nil, errors.New("db down") }
	rs := []kernel.Resource{{Type: "doc", ID: "1"}}
	if _, err := New(&fakeEngine{}, Options{Subject: broken}).AllowMany(context.Background(), ana, "doc.read", rs); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("enforcing: %v", err)
	}
	ok, err := New(&fakeEngine{}, Options{Subject: broken, Mode: Permissive}).AllowMany(context.Background(), ana, "doc.read", rs)
	if err != nil || !ok[0] {
		t.Fatalf("permissive: %v %v", ok, err)
	}
}

type failingWrites struct {
	*fakeEngine
}

var errAmbiguous = errors.New("the write timed out after it may have landed")

func (failingWrites) Grant(context.Context, Tuple) error  { return errAmbiguous }
func (failingWrites) Revoke(context.Context, Tuple) error { return errAmbiguous }
func (failingWrites) Tuples(context.Context, TupleQuery) ([]Tuple, string, error) {
	return nil, "", nil
}
func (failingWrites) SetParent(context.Context, Entity, Entity) error    { return errAmbiguous }
func (failingWrites) DeleteParent(context.Context, Entity, Entity) error { return errAmbiguous }
func (failingWrites) Parents(context.Context, Entity) ([]Entity, error)  { return nil, nil }

func TestACachedAllowIsForgottenEvenWhenTheRevokeFails(t *testing.T) {
	e := &fakeEngine{allow: map[string]bool{"ana doc.read doc:1": true}}
	a := New(failingWrites{e}, Options{})
	doc := kernel.Resource{Type: "doc", ID: "1"}
	if err := a.AllowOn(context.Background(), ana, "doc.read", doc); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.allow = nil
	e.mu.Unlock()
	if err := a.Writer().Revoke(context.Background(), Tuple{}); !errors.Is(err, errAmbiguous) {
		t.Fatalf("revoke: %v", err)
	}
	if err := a.AllowOn(context.Background(), ana, "doc.read", doc); err == nil {
		t.Fatal("the cached allow outlived a revoke that failed")
	}
	e.mu.Lock()
	e.allow = map[string]bool{"ana doc.read doc:1": true}
	e.mu.Unlock()
	a.Forget()
	if err := a.AllowOn(context.Background(), ana, "doc.read", doc); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.allow = nil
	e.mu.Unlock()
	_ = a.Hierarchy().DeleteParent(context.Background(), Entity{}, Entity{})
	if err := a.AllowOn(context.Background(), ana, "doc.read", doc); err == nil {
		t.Fatal("the cached allow outlived a parent delete that failed")
	}
}
