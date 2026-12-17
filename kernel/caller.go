package kernel

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/atdevice"
)

// Via names the road a call came in by.
type Via string

const (
	ViaIPC       Via = "ipc"
	ViaWebSocket Via = "ws"
	ViaMCP       Via = "mcp"
	ViaCLI       Via = "cli"
	ViaConnect   Via = "connect"
	ViaREST      Via = "rest"
	ViaWebhook   Via = "webhook"
	// ViaInternal is a call the process makes itself, such as a module invoking a command;
	// it is the only road the gate lets in with no principal.
	ViaInternal Via = "internal"
)

type viaKey struct{}

func WithVia(ctx context.Context, v Via) context.Context {
	return context.WithValue(ctx, viaKey{}, v)
}

// ViaFrom is empty when no transport named the road.
func ViaFrom(ctx context.Context) Via {
	v, _ := ctx.Value(viaKey{}).(Via)
	return v
}

type actKey struct{}

// WithAct records who acts for whom, the person who started the call first and the
// caller nearest this service last. The slice is copied.
func WithAct(ctx context.Context, chain []Principal) context.Context {
	return context.WithValue(ctx, actKey{}, slices.Clone(chain))
}

// ActFrom is nil when the caller acts for no one but itself. The slice is a copy.
func ActFrom(ctx context.Context) []Principal {
	chain, _ := ctx.Value(actKey{}).([]Principal)
	return slices.Clone(chain)
}

// AuthInfo is how the caller signed in: Acr and Amr as the identity provider stated them
// (OIDC Core 2), when, and the session it belongs to.
type AuthInfo struct {
	Acr      string
	Amr      []string
	AuthTime time.Time
	Session  string
}

// AtDevice reports whether the caller is the person signed in to the machine the call runs on,
// through a window or the command line. Only scorix core marks a call so; a MaxAge never asks
// that person again.
func AtDevice(ctx context.Context) bool {
	kind, id, ok := atdevice.Marked(ctx)
	if !ok {
		return false
	}
	p, named := PrincipalFrom(ctx)
	via := ViaFrom(ctx)
	return named && string(p.Kind) == kind && p.ID == id && (via == ViaIPC || via == ViaCLI)
}

// Satisfies reports whether this sign-in meets acr: the same acr, or a method in Amr of
// that name, such as "mfa". An empty acr is met by anything.
func (a AuthInfo) Satisfies(acr string) bool {
	return acr == "" || a.Acr == acr || slices.Contains(a.Amr, acr)
}

type authInfoKey struct{}

func WithAuthInfo(ctx context.Context, a AuthInfo) context.Context {
	a.Amr = slices.Clone(a.Amr)
	return context.WithValue(ctx, authInfoKey{}, a)
}

// AuthInfoFrom reports false when the authenticator said nothing about how the caller signed in.
func AuthInfoFrom(ctx context.Context) (AuthInfo, bool) {
	a, ok := ctx.Value(authInfoKey{}).(AuthInfo)
	a.Amr = slices.Clone(a.Amr)
	return a, ok
}

type confirmedKey struct{}

// WithConfirmed marks a call a person confirmed, such as an agent's tool call a user approved.
func WithConfirmed(ctx context.Context) context.Context {
	return context.WithValue(ctx, confirmedKey{}, true)
}

func ConfirmedFrom(ctx context.Context) bool {
	ok, _ := ctx.Value(confirmedKey{}).(bool)
	return ok
}

// ErrNotMine is what an Authenticator in a Chain returns when the call carries no credential
// of its kind, so the next one is asked. Any other error ends the chain.
var ErrNotMine = errors.New("kernel: no credential of this kind")

// Chain asks each Authenticator in turn. One that recognises the credential decides: a wrong
// token is refused, never passed on to a weaker authenticator. When none recognises it the
// call is refused as unauthenticated.
func Chain(as ...Authenticator) Authenticator {
	return AuthenticatorFunc(func(ctx context.Context, call Call) (context.Context, error) {
		for _, a := range as {
			out, err := a.Authenticate(ctx, call)
			if errors.Is(err, ErrNotMine) {
				continue
			}
			return out, err
		}
		return nil, errNoCredential
	})
}

var errNoCredential = fault.New(fault.CodeUnauthenticated, "this call needs a credential")
