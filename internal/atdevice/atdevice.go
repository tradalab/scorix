package atdevice

import "context"

type key struct{}

type mark struct{ kind, id string }

func Mark(ctx context.Context, kind, id string) context.Context {
	return context.WithValue(ctx, key{}, mark{kind: kind, id: id})
}

func Clear(ctx context.Context) context.Context {
	if _, ok := ctx.Value(key{}).(mark); !ok {
		return ctx
	}
	return context.WithValue(ctx, key{}, nil)
}

func Marked(ctx context.Context) (kind, id string, ok bool) {
	m, ok := ctx.Value(key{}).(mark)
	return m.kind, m.id, ok
}
