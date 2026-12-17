package authz

import (
	"context"

	"github.com/tradalab/scorix/kernel"
)

// Hierarchy is the Engine's Hierarchy, nil when it keeps none; each change Forgets, even one that fails.
func (a *Authorizer) Hierarchy() Hierarchy {
	h, ok := a.e.(Hierarchy)
	if !ok {
		return nil
	}
	return forgetfulHierarchy{h: h, a: a}
}

// Writer is the Engine's Writer, nil when it keeps no tuples; each change Forgets, even one that fails.
func (a *Authorizer) Writer() Writer {
	w, ok := a.e.(Writer)
	if !ok {
		return nil
	}
	return forgetfulWriter{w: w, a: a}
}

func (a *Authorizer) forgetAfter(ctx context.Context, err error) error {
	a.Forget()
	kernel.AfterCommit(ctx, func(context.Context) { a.Forget() })
	return err
}

type forgetfulHierarchy struct {
	h Hierarchy
	a *Authorizer
}

func (f forgetfulHierarchy) SetParent(ctx context.Context, child, parent Entity) error {
	return f.a.forgetAfter(ctx, f.h.SetParent(ctx, child, parent))
}

func (f forgetfulHierarchy) DeleteParent(ctx context.Context, child, parent Entity) error {
	return f.a.forgetAfter(ctx, f.h.DeleteParent(ctx, child, parent))
}

func (f forgetfulHierarchy) Parents(ctx context.Context, child Entity) ([]Entity, error) {
	return f.h.Parents(ctx, child)
}

type forgetfulWriter struct {
	w Writer
	a *Authorizer
}

func (f forgetfulWriter) Grant(ctx context.Context, t Tuple) error {
	return f.a.forgetAfter(ctx, f.w.Grant(ctx, t))
}

func (f forgetfulWriter) Revoke(ctx context.Context, t Tuple) error {
	return f.a.forgetAfter(ctx, f.w.Revoke(ctx, t))
}

func (f forgetfulWriter) Tuples(ctx context.Context, q TupleQuery) ([]Tuple, string, error) {
	return f.w.Tuples(ctx, q)
}
