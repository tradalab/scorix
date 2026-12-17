package kernel

import (
	"context"
	"errors"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func named(id string) Authenticator {
	return AuthenticatorFunc(func(ctx context.Context, _ Call) (context.Context, error) {
		return WithPrincipal(ctx, Principal{Kind: User, ID: id}), nil
	})
}

var notMine = AuthenticatorFunc(func(context.Context, Call) (context.Context, error) { return nil, ErrNotMine })

func TestChainAsksTheNextOnlyWhenACredentialIsNotItsKind(t *testing.T) {
	ctx, err := Chain(notMine, named("ana"), named("bo")).Authenticate(context.Background(), Call{})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := PrincipalFrom(ctx); p.ID != "ana" {
		t.Errorf("principal = %+v, want the first that recognised the call", p)
	}
}

func TestChainNeverPassesAWrongCredentialToAWeakerAuthenticator(t *testing.T) {
	wrong := AuthenticatorFunc(func(context.Context, Call) (context.Context, error) {
		return nil, fault.New(fault.CodeUnauthenticated, "bad signature")
	})
	if _, err := Chain(wrong, named("anyone")).Authenticate(context.Background(), Call{}); err == nil {
		t.Fatal("a token that failed to verify fell through to the next authenticator")
	}
}

func TestChainWithNoTakerRefusesAsUnauthenticated(t *testing.T) {
	_, err := Chain(notMine, notMine).Authenticate(context.Background(), Call{})
	if fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("err = %v", err)
	}
}

func TestActAndAuthInfoAreCopiesTheCallerCannotChangeLater(t *testing.T) {
	chain := []Principal{{Kind: User, ID: "ana"}}
	amr := []string{"pwd"}
	ctx := WithAuthInfo(WithAct(context.Background(), chain), AuthInfo{Amr: amr})
	chain[0].ID, amr[0] = "mallory", "mfa"
	if got := ActFrom(ctx); got[0].ID != "ana" {
		t.Errorf("act changed under the context: %v", got)
	}
	if info, _ := AuthInfoFrom(ctx); info.Satisfies("mfa") {
		t.Error("amr changed under the context")
	}
}

func TestSatisfiesTakesTheAcrOrAMethodOfThatName(t *testing.T) {
	cases := []struct {
		info AuthInfo
		want string
		ok   bool
	}{
		{AuthInfo{}, "", true},
		{AuthInfo{Acr: "urn:mfa"}, "urn:mfa", true},
		{AuthInfo{Amr: []string{"pwd", "mfa"}}, "mfa", true},
		{AuthInfo{Acr: "pwd", Amr: []string{"pwd"}}, "mfa", false},
	}
	for _, c := range cases {
		if got := c.info.Satisfies(c.want); got != c.ok {
			t.Errorf("%+v.Satisfies(%q) = %v", c.info, c.want, got)
		}
	}
}

func TestAnAgentReadsAndRepeatsButDoesNotChangeByDefault(t *testing.T) {
	agent := Principal{Kind: Agent, ID: "claude"}
	ctx := context.Background()
	for _, e := range []Effect{EffectReadonly, EffectIdempotent} {
		if err := admit(Rule{Effect: e}, ctx, agent, nil); err != nil {
			t.Errorf("%s refused: %v", e, err)
		}
	}
	for _, e := range []Effect{EffectMutating, EffectDestructive, EffectUnknown} {
		if err := admit(Rule{Effect: e}, ctx, agent, nil); fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("%q let through: %v", e, err)
		}
	}
	if err := admit(Rule{Effect: EffectDestructive}, ctx, Principal{Kind: User}, nil); err != nil {
		t.Errorf("the agent rule caught a person: %v", err)
	}
}

func TestTheContractWidensOrNarrowsWhatAnAgentMayDo(t *testing.T) {
	agent := Principal{Kind: Agent}
	ctx := context.Background()
	if err := admit(Rule{Effect: EffectDestructive, Agent: AgentAllow}, ctx, agent, nil); err != nil {
		t.Errorf("AgentAllow refused: %v", err)
	}
	if err := admit(Rule{Effect: EffectReadonly, Agent: AgentDeny}, ctx, agent, nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("AgentDeny let a read through: %v", err)
	}
	confirm := Rule{Effect: EffectMutating, Agent: AgentConfirm}
	if err := admit(confirm, ctx, agent, nil); fault.CodeOf(err) != fault.CodeConfirm {
		t.Errorf("unconfirmed = %v", err)
	}
	if err := admit(confirm, WithConfirmed(ctx), agent, nil); err != nil {
		t.Errorf("confirmed refused: %v", err)
	}
}

func TestAWeakSignInIsAskedToStepUpBeforeThePolicyIsAsked(t *testing.T) {
	asked := false
	pol := PolicyFunc(func(context.Context, Principal, string) error { asked = true; return nil })
	rule := Rule{Acr: "mfa", Permission: "keys.flush"}
	ana := Principal{Kind: User, ID: "ana"}
	err := admit(rule, WithAuthInfo(context.Background(), AuthInfo{Amr: []string{"pwd"}}), ana, pol)
	var fe *fault.Error
	if !errors.As(err, &fe) || fe.Code != fault.CodeStepUp || fe.Details["acr"] != "mfa" {
		t.Fatalf("err = %v", err)
	}
	if asked {
		t.Error("the policy was asked for a caller that has to step up first")
	}
	if err := admit(rule, WithAuthInfo(context.Background(), AuthInfo{Amr: []string{"pwd", "mfa"}}), ana, pol); err != nil || !asked {
		t.Fatalf("a strong sign-in: err %v, asked %v", err, asked)
	}
}
