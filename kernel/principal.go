// Package kernel holds what every transport and host agree on about a call: who makes it
// and how that is decided. It imports nothing above the base tier.
package kernel

import (
	"context"
	"net/http"
	"sync"

	"github.com/tradalab/scorix/observe"
)

type Kind string

const (
	Anonymous Kind = "anonymous"
	User      Kind = "user"
	Service   Kind = "service"
	Agent     Kind = "agent"
)

// Principal is the caller a transport established; the zero value is no caller at all.
type Principal struct {
	Kind Kind
	ID   string
}

type principalKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom reports false when no Authenticator ran for this call.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Call is what an Authenticator sees of a request before its body is read.
type Call struct {
	Procedure string
	Header    http.Header
	// Anonymous is true when the contract lets this procedure run with no signed-in caller;
	// the Authenticator then names a kernel.Anonymous principal instead of refusing.
	Anonymous bool
	// Peer is the network address the call came from, as http.Request.RemoteAddr; empty
	// when the transport does not say.
	Peer string
	// Secure is true when the request came over HTTPS, directly or as a proxy forwarded it.
	Secure bool
}

// Authenticator decides who makes a call. The context it returns is the one the handler
// runs with; an error refuses the call and is sent to the caller as is.
type Authenticator interface {
	Authenticate(ctx context.Context, call Call) (context.Context, error)
}

// Enter marks ctx as running procedure for p: every line logged through observe.Log(ctx)
// names both. Transports call it once the Authenticator accepted the call.
func Enter(ctx context.Context, procedure string, p Principal) context.Context {
	ctx = context.WithValue(ctx, procedureKey{}, &entered{procedure: procedure})
	return observe.With(ctx, "procedure", procedure, "principal", string(p.Kind)+":"+p.ID)
}

type procedureKey struct{}

type entered struct {
	procedure string
	mu        sync.Mutex
	seen      map[string]bool
}

// ProcedureFrom is the procedure Enter marked ctx as running, or "".
func ProcedureFrom(ctx context.Context) string {
	if c, ok := ctx.Value(procedureKey{}).(*entered); ok {
		return c.procedure
	}
	return ""
}

// FirstInCall is true the first time key is asked within the call Enter marked ctx as running,
// and false outside any call.
func FirstInCall(ctx context.Context, key string) bool {
	c, ok := ctx.Value(procedureKey{}).(*entered)
	if !ok {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen[key] {
		return false
	}
	if c.seen == nil {
		c.seen = map[string]bool{}
	}
	c.seen[key] = true
	return true
}

type AuthenticatorFunc func(ctx context.Context, call Call) (context.Context, error)

func (f AuthenticatorFunc) Authenticate(ctx context.Context, call Call) (context.Context, error) {
	return f(ctx, call)
}
