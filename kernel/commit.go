package kernel

import "context"

type commitKey struct{}

// WithCommit marks ctx as inside a unit of work that runs, once it commits, each function
// defer is given; a store's transaction helper sets it.
func WithCommit(ctx context.Context, deferFn func(func(context.Context))) context.Context {
	return context.WithValue(ctx, commitKey{}, deferFn)
}

// AfterCommit runs fn once the unit of work ctx carries commits, or at once outside one.
func AfterCommit(ctx context.Context, fn func(context.Context)) {
	if d, ok := ctx.Value(commitKey{}).(func(func(context.Context))); ok && d != nil {
		d(fn)
		return
	}
	fn(ctx)
}
