package txtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/workload"
)

const bff = "spiffe://tradalab.local/sa/people-bff"

var asService = kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
	if who := call.Header.Get("X-Test-Caller"); who != "" {
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Service, ID: who}), nil
	}
	return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "mallory"}), nil
})

func issuer(t testing.TB) (*Issuer, *httptest.Server) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	i := &Issuer{Key: k, KeyID: "k1"}
	srv := httptest.NewServer(i.JWKS())
	t.Cleanup(srv.Close)
	i.Issuer = srv.URL
	return i, srv
}

func receiver(t *testing.T, i *Issuer, srv *httptest.Server) *Authenticator {
	t.Helper()
	a, err := NewAuthenticator(Authenticator{Service: asService, Audience: "people-rpc", Issuers: map[string]string{i.Issuer: srv.URL}, Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func signedIn(p kernel.Principal) context.Context {
	ctx := kernel.Enter(kernel.WithPrincipal(context.Background(), p), "/people.v1.People/Get", p)
	return kernel.WithAuthInfo(ctx, kernel.AuthInfo{Acr: "mfa", Amr: []string{"pwd", "otp"}, AuthTime: time.Unix(1_800_000_000, 0)})
}

func from(service, token string) kernel.Call {
	h := http.Header{}
	if service != "" {
		h.Set("X-Test-Caller", service)
	}
	if token != "" {
		h.Set(Header, token)
	}
	return kernel.Call{Header: h}
}

func TestTheReceiverSeesThePersonTheCallerActedForAndHowTheySignedIn(t *testing.T) {
	i, srv := issuer(t)
	tok, err := i.Mint(signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"}), "people-rpc")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := receiver(t, i, srv).Authenticate(context.Background(), from(bff, tok))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := kernel.PrincipalFrom(ctx)
	info, _ := kernel.AuthInfoFrom(ctx)
	act := kernel.ActFrom(ctx)
	if p != (kernel.Principal{Kind: kernel.User, ID: "ana"}) || !info.Satisfies("mfa") || info.AuthTime.Unix() != 1_800_000_000 {
		t.Fatalf("principal %+v info %+v", p, info)
	}
	if len(act) != 2 || act[1] != (kernel.Principal{Kind: kernel.Service, ID: bff}) {
		t.Fatalf("act = %+v", act)
	}
	claims := jwt.MapClaims{}
	_, _, _ = jwt.NewParser().ParseUnverified(tok, claims)
	if claims["scope"] != "/people.v1.People/Get" || claims["req_wl"] != i.Issuer || claims["txn"] == "" || claims["exp"].(float64)-claims["iat"].(float64) != 60 {
		t.Fatalf("claims = %v", claims)
	}
}

func TestAnAgentsChainSurvivesTheHop(t *testing.T) {
	i, srv := issuer(t)
	ana, bot := kernel.Principal{Kind: kernel.User, ID: "ana"}, kernel.Principal{Kind: kernel.Agent, ID: "mcp:claude"}
	ctx := kernel.WithAct(kernel.WithPrincipal(context.Background(), bot), []kernel.Principal{ana, bot})
	tok, err := i.Mint(ctx, "people-rpc")
	if err != nil {
		t.Fatal(err)
	}
	got, err := receiver(t, i, srv).Authenticate(context.Background(), from(bff, tok))
	if err != nil {
		t.Fatal(err)
	}
	act := kernel.ActFrom(got)
	if p, _ := kernel.PrincipalFrom(got); p != ana || len(act) != 3 || act[1] != bot || act[2].ID != bff {
		t.Fatalf("principal %+v act %+v", p, act)
	}
}

func TestATokenThatDoesNotHoldOrComesFromANonServiceIsRefused(t *testing.T) {
	i, srv := issuer(t)
	rcv := receiver(t, i, srv)
	ana := signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"})
	good, _ := i.Mint(ana, "people-rpc")
	other, _ := i.Mint(ana, "billing-rpc")
	stale := &Issuer{Key: i.Key, KeyID: "k1", Issuer: i.Issuer, now: func() time.Time { return time.Now().Add(-time.Hour) }}
	expired, _ := stale.Mint(ana, "people-rpc")
	stranger, _ := issuer(t)
	foreign, _ := stranger.Mint(ana, "people-rpc")
	forger := &Issuer{Key: stranger.Key, KeyID: "k1", Issuer: i.Issuer}
	forged, _ := forger.Mint(ana, "people-rpc")
	plain := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"iss": i.Issuer, "aud": "people-rpc", "sub": "ana", "exp": time.Now().Add(time.Minute).Unix()})
	plain.Header["kid"] = "k1"
	untyped, _ := plain.SignedString(i.Key)
	for name, c := range map[string]kernel.Call{
		"from a browser":     from("", good),
		"for another":        from(bff, other),
		"expired":            from(bff, expired),
		"untrusted issuer":   from(bff, foreign),
		"forged":             from(bff, forged),
		"another JWT kind":   from(bff, untyped),
		"tampered":           from(bff, good[:len(good)-4]+"AAAA"),
		"not a token at all": from(bff, "hello"),
	} {
		if _, err := rcv.Authenticate(context.Background(), c); !unauthenticated(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ctx, err := rcv.Authenticate(context.Background(), from(bff, ""))
	if p, _ := kernel.PrincipalFrom(ctx); err != nil || p.Kind != kernel.Service {
		t.Errorf("a service with no token: %+v %v", p, err)
	}
}

func unauthenticated(err error) bool {
	return fault.CodeOf(err) == fault.CodeUnauthenticated || connect.CodeOf(err) == connect.CodeUnauthenticated
}

func TestOnlyAPersonOrAgentIsMintedAndTheHeaderStaysOffOtherwise(t *testing.T) {
	i, _ := issuer(t)
	for _, ctx := range []context.Context{context.Background(), kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.Service, ID: "x"}), kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.Anonymous})} {
		if _, err := i.Mint(ctx, "a"); !errors.Is(err, ErrNoSubject) {
			t.Errorf("%v", err)
		}
		h := http.Header{}
		i.ClientHeader("a")(ctx, h)
		if h.Get(Header) != "" {
			t.Error("a call with no subject got a token")
		}
	}
	h := http.Header{}
	i.ClientHeader("a")(signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"}), h)
	if h.Get(Header) == "" {
		t.Error("a signed-in call got no token")
	}
	if _, err := NewAuthenticator(Authenticator{Audience: "a", Issuers: map[string]string{"i": "u"}}); err == nil {
		t.Error("a receiver with no service check was built")
	}
}

func TestAServiceMidMoveTakesBothFormsAndOneThatMovedTakesOnlyTheNew(t *testing.T) {
	i, srv := issuer(t)
	certOnly := kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		if call.Header.Get("X-Test-Caller") == "" {
			return nil, kernel.ErrNotMine
		}
		return asService(ctx, call)
	})
	txn, err := NewAuthenticator(Authenticator{Service: certOnly, Audience: "people-rpc", Issuers: map[string]string{i.Issuer: srv.URL}, Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := i.Mint(signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"}), "people-rpc")
	modern := from(bff, tok)
	old := kernel.Call{Header: http.Header{"X-Service-Token": {"s"}, "X-User-Id": {"u-1"}}}
	moving := kernel.Chain(txn, workload.Legacy{Tokens: []string{"s"}, Seen: func(context.Context, string) {}})
	moved := kernel.Chain(txn)
	for name, c := range map[string]struct {
		auth kernel.Authenticator
		call kernel.Call
		who  string
	}{
		"moving, new form": {moving, modern, "ana"},
		"moving, old form": {moving, old, "u-1"},
		"moved, new form":  {moved, modern, "ana"},
	} {
		ctx, err := c.auth.Authenticate(context.Background(), c.call)
		if p, _ := kernel.PrincipalFrom(ctx); err != nil || p.ID != c.who {
			t.Errorf("%s: %+v %v", name, p, err)
		}
	}
	if _, err := moved.Authenticate(context.Background(), old); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Errorf("a moved service took the shared token: %v", err)
	}
}

func hop(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	i, srv := issuer(t)
	tok, err := i.Mint(ctx, "people-rpc")
	if err != nil {
		t.Fatal(err)
	}
	got, err := receiver(t, i, srv).Authenticate(context.Background(), from(bff, tok))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

var allowAll = kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })

func admit(ctx context.Context, r kernel.Rule) error {
	p, _ := kernel.PrincipalFrom(ctx)
	_, err := r.AdmitRequest(ctx, p, allowAll)
	return err
}

func TestAnAccessTokensLimitHoldsAtTheNextService(t *testing.T) {
	ana := signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"})
	limited := hop(t, kernel.WithAbilities(ana, []string{"docs.read"}))
	if err := admit(limited, kernel.Rule{Permission: "docs.read"}); err != nil {
		t.Errorf("a permission the token carries: %v", err)
	}
	if err := admit(limited, kernel.Rule{Permission: "docs.delete"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("a permission the token lacks: %v", err)
	}
	if err := admit(hop(t, kernel.WithAbilities(ana, nil)), kernel.Rule{Permission: "docs.read"}); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("a token that carries nothing: %v", err)
	}
	if err := admit(hop(t, ana), kernel.Rule{Permission: "docs.delete"}); err != nil {
		t.Errorf("a sign-in without a limit: %v", err)
	}
}

func TestAnAgentIsStillAnAgentAtTheNextService(t *testing.T) {
	ana, bot := kernel.Principal{Kind: kernel.User, ID: "ana"}, kernel.Principal{Kind: kernel.Agent, ID: "mcp:claude"}
	ctx := kernel.WithAct(kernel.WithPrincipal(context.Background(), bot), []kernel.Principal{ana, bot})
	destroy := kernel.Rule{Effect: kernel.EffectDestructive}
	if err := admit(hop(t, ctx), destroy); fault.CodeOf(err) != fault.CodeDenied {
		t.Errorf("an agent destroyed through a second service: %v", err)
	}
	confirm := kernel.Rule{Effect: kernel.EffectDestructive, Agent: kernel.AgentConfirm}
	if err := admit(hop(t, ctx), confirm); fault.CodeOf(err) != fault.CodeConfirm {
		t.Errorf("an unconfirmed call: %v", err)
	}
	if err := admit(hop(t, kernel.WithConfirmed(ctx)), confirm); err != nil {
		t.Errorf("a call the person confirmed: %v", err)
	}
	if err := admit(hop(t, kernel.WithPrincipal(context.Background(), ana)), destroy); err != nil {
		t.Errorf("the person alone: %v", err)
	}
}

func TestMalformedAbilitiesAreRefusedNotIgnored(t *testing.T) {
	for _, raw := range []any{"docs.read", []any{1}, nil} {
		if _, err := abilitiesOf(raw); !unauthenticated(err) {
			t.Errorf("%v: %v", raw, err)
		}
	}
}
