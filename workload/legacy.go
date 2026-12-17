package workload

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

// LegacyIdentity is what a caller of the shared-token era said about the person, unverified,
// with Email and Name as sent.
type LegacyIdentity struct {
	UserID, Email, Name, OrgID, OrgRole string
}

type legacyKey struct{}

// LegacyFrom reports false unless Legacy admitted ctx's call.
func LegacyFrom(ctx context.Context) (LegacyIdentity, bool) {
	id, ok := ctx.Value(legacyKey{}).(LegacyIdentity)
	return id, ok
}

// Legacy admits the X-Service-Token and x-user-* headers of the suite's rpcauth while services
// move to mTLS and transaction tokens. A call without the header is kernel.ErrNotMine; with no
// Tokens every call is refused. Seen runs for each admitted call; nil logs a warning.
type Legacy struct {
	Tokens      []string
	ServiceOnly map[string]bool
	Seen        func(ctx context.Context, procedure string)
}

func (l Legacy) Authenticate(ctx context.Context, call kernel.Call) (context.Context, error) {
	got := call.Header.Get("X-Service-Token")
	if got == "" {
		return nil, kernel.ErrNotMine
	}
	sum := sha256.Sum256([]byte(got))
	match := 0
	for _, t := range l.Tokens {
		if t == "" {
			continue
		}
		want := sha256.Sum256([]byte(t))
		match |= subtle.ConstantTimeCompare(sum[:], want[:])
	}
	if match != 1 {
		return nil, fault.New(fault.CodeUnauthenticated, "invalid service token")
	}
	id := LegacyIdentity{
		UserID: call.Header.Get("X-User-Id"), Email: call.Header.Get("X-User-Email"), Name: call.Header.Get("X-User-Name"),
		OrgID: call.Header.Get("X-Org-Id"), OrgRole: call.Header.Get("X-Org-Role"),
	}
	p := kernel.Principal{Kind: kernel.User, ID: id.UserID}
	if id.UserID == "" {
		if !l.ServiceOnly[call.Procedure] {
			return nil, fault.New(fault.CodeUnauthenticated, "missing actor (x-user-id)")
		}
		p = kernel.Principal{Kind: kernel.Service, ID: "service-token"}
	}
	ctx = context.WithValue(ctx, legacyKey{}, id)
	if l.Seen != nil {
		l.Seen(ctx, call.Procedure)
	} else {
		observe.Log(ctx).Warn("auth: a call came in on the shared service token; move its caller to mTLS and a transaction token", "procedure", call.Procedure)
	}
	return kernel.WithPrincipal(ctx, p), nil
}
