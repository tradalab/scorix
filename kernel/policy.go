package kernel

import (
	"context"
	"slices"
	"time"

	"github.com/tradalab/scorix/fault"
)

// Policy decides whether p holds permission; a nil error lets the call through.
type Policy interface {
	Allow(ctx context.Context, p Principal, permission string) error
}

type PolicyFunc func(ctx context.Context, p Principal, permission string) error

func (f PolicyFunc) Allow(ctx context.Context, p Principal, permission string) error {
	return f(ctx, p, permission)
}

// Effect is what a procedure does to the state behind it, as (scorix.v1.rpc) effect says.
type Effect string

const (
	EffectUnknown     Effect = ""
	EffectReadonly    Effect = "readonly"
	EffectIdempotent  Effect = "idempotent"
	EffectMutating    Effect = "mutating"
	EffectDestructive Effect = "destructive"
)

// AgentAccess is what an Agent principal may do with a procedure. The default lets an agent
// read and repeat but not change or destroy, and treats an unknown effect as a change.
type AgentAccess int

const (
	AgentDefault AgentAccess = iota
	AgentAllow
	AgentConfirm
	AgentDeny
)

// Rule is what the contract says about one procedure, as (scorix.v1.rpc) declares it.
// AdmitRequest enforces Effect, Agent, Acr and Permission; a transport applies Timeout, Replay
// and Audit, and passes Anonymous to its Authenticator as Call.Anonymous.
type Rule struct {
	Timeout      time.Duration
	Permission   string
	Replay       bool
	Audit        bool
	Effect       Effect
	Agent        AgentAccess
	Acr          string
	Anonymous    bool
	MaxAge       time.Duration
	Resource     ResourceRef
	ResourceList string
	ListKey      string
	HideDenied   bool
	// FilterInHandler marks a listing whose handler applies the Filter itself, as when an
	// element is visible through a related resource; no PostFilter runs on its response.
	FilterInHandler bool
	// Rates bound how often the procedure is called; a transport counts them in its Limiter.
	Rates []Rate
	// Caps bound how many calls of the procedure run at once; a transport counts them in its InFlight.
	Caps []Cap
	// Background marks work nobody is waiting for; a server that sheds load refuses it first.
	Background bool
}

func (r Rule) admitCaller(ctx context.Context, p Principal) error {
	if p.Kind == Agent || slices.ContainsFunc(ActFrom(ctx), func(q Principal) bool { return q.Kind == Agent }) {
		if err := r.admitAgent(ctx); err != nil {
			return err
		}
	}
	if r.Acr != "" {
		info, _ := AuthInfoFrom(ctx)
		if !info.Satisfies(r.Acr) {
			return fault.Errorf(fault.CodeStepUp, "this call needs a sign-in of %s", r.Acr).With("acr", r.Acr)
		}
	}
	return nil
}

func (r Rule) refusal(err error) error {
	if err == nil || fault.CodeOf(err) != "" {
		return err
	}
	return fault.Errorf(fault.CodeDenied, "this call needs %s: %v", r.Permission, err).With("permission", r.Permission)
}

// TimeoutOr is r.Timeout, or fallback when r sets none.
func (r Rule) TimeoutOr(fallback time.Duration) time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return fallback
}

func (r Rule) admitAgent(ctx context.Context) error {
	switch r.Agent {
	case AgentAllow:
		return nil
	case AgentDeny:
		return fault.New(fault.CodeDenied, "an agent may not make this call")
	case AgentConfirm:
		if ConfirmedFrom(ctx) {
			return nil
		}
		return fault.New(fault.CodeConfirm, "a person must confirm this call before an agent makes it")
	}
	if r.Effect == EffectReadonly || r.Effect == EffectIdempotent {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "an agent may not make a %s call unless the contract allows it", effectWord(r.Effect))
}

func effectWord(e Effect) string {
	if e == EffectUnknown {
		return "state-changing"
	}
	return string(e)
}
