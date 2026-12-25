package mcp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/oidc"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

type issuer struct {
	*httptest.Server
	key *ecdsa.PrivateKey
}

func newIssuer(t *testing.T) *issuer {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	b64 := base64.RawURLEncoding.EncodeToString
	is := &issuer{key: k}
	pub, _ := k.PublicKey.Bytes()
	is.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "EC", "kid": "k", "crv": "P-256", "x": b64(pub[1:33]), "y": b64(pub[33:])}}})
	}))
	t.Cleanup(is.Close)
	return is
}

func (is *issuer) token(t *testing.T, aud, azp string, extra ...jwt.MapClaims) string {
	claims := jwt.MapClaims{"iss": "https://idp.test", "aud": aud, "sub": "ana", "jti": "at-1", "exp": time.Now().Add(time.Hour).Unix()}
	if azp != "" {
		claims["azp"] = azp
	}
	for _, e := range extra {
		maps.Copy(claims, e)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = "k"
	s, err := tok.SignedString(is.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func remote(t *testing.T) (*httptest.Server, *issuer, string) {
	t.Helper()
	is := newIssuer(t)
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	resource := srv.URL + "/mcp"
	ids, err := oidc.New(oidc.Config{Issuer: "https://idp.test", Audiences: []string{resource, "other"}, JWKSURL: is.URL, UserClaim: "sub"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMux(Options{Auth: AgentAuth(ids, resource), Timeout: 5 * time.Second, Audit: func(context.Context, Event) {}, Resource: &Resource{URL: resource, AuthorizationServers: []string{"https://idp.test"}, Scopes: []string{"mcp"}}})
	if err != nil {
		t.Fatal(err)
	}
	Register(m, Tool{Name: "whoami", Procedure: "/acme.Things/Get", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true, Rule: kernel.Rule{Effect: kernel.EffectReadonly}},
		func(ctx context.Context, in *testpb.Thing) (*testpb.Thing, error) {
			p, _ := kernel.PrincipalFrom(ctx)
			act := kernel.ActFrom(ctx)
			return &testpb.Thing{Id: string(p.Kind) + "=" + p.ID + " for " + act[0].ID}, nil
		})
	mux := http.NewServeMux()
	mux.Handle("/mcp", m)
	mux.Handle(m.MetadataPath(), m.Metadata())
	h = mux
	return srv, is, resource
}

func TestARemoteClientFollowsThe401ToTheMetadataAndThenCallsAsAnAgent(t *testing.T) {
	srv, is, resource := remote(t)
	body := call("whoami", `{}`)
	res, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	m := regexp.MustCompile(`^Bearer resource_metadata="([^"]+)"$`).FindStringSubmatch(res.Header.Get("WWW-Authenticate"))
	if res.StatusCode != http.StatusUnauthorized || m == nil {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	if m[1] != srv.URL+"/.well-known/oauth-protected-resource/mcp" {
		t.Fatalf("metadata at %q", m[1])
	}
	meta, err := http.Get(m[1])
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	_ = json.NewDecoder(meta.Body).Decode(&doc)
	_ = meta.Body.Close()
	if doc.Resource != resource || len(doc.AuthorizationServers) != 1 {
		t.Fatalf("metadata %+v", doc)
	}
	mcpSrv := &httptest.Server{URL: srv.URL + "/mcp"}
	code, out := post(t, mcpSrv, is.token(t, resource, "claude-desktop"), body)
	text, _ := json.Marshal(out)
	if code != 200 || !strings.Contains(string(text), `agent=mcp:claude-desktop for ana`) {
		t.Fatalf("%d %s", code, text)
	}
}

func TestAnAgentActsOnlyWithinTheScopeOfItsToken(t *testing.T) {
	is := newIssuer(t)
	const resource = "https://app.test/mcp"
	ids, err := oidc.New(oidc.Config{Issuer: "https://idp.test", Audiences: []string{resource}, JWKSURL: is.URL, UserClaim: "sub"})
	if err != nil {
		t.Fatal(err)
	}
	everything := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	for _, c := range []struct {
		name   string
		claims jwt.MapClaims
		allow  bool
	}{
		{"no scope claim leaves the policy to decide", nil, true},
		{"the scope names the permission", jwt.MapClaims{"scope": "openid doc.read"}, true},
		{"the scope names another", jwt.MapClaims{"scope": "openid doc.write"}, false},
		{"an empty scope", jwt.MapClaims{"scope": ""}, false},
		{"a star is a scope name, not a wildcard", jwt.MapClaims{"scope": "*"}, false},
		{"a malformed scope", jwt.MapClaims{"scope": 7}, false},
		{"scp as a list", jwt.MapClaims{"scp": []string{"doc.read"}}, true},
		{"scp as a list naming another", jwt.MapClaims{"scp": []string{"doc.write"}}, false},
	} {
		h := http.Header{"Authorization": {"Bearer " + is.token(t, resource, "claude", c.claims)}}
		ctx, err := AgentAuth(ids, resource).Authenticate(t.Context(), kernel.Call{Header: h})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		p, _ := kernel.PrincipalFrom(ctx)
		_, err = kernel.Rule{Effect: kernel.EffectReadonly, Permission: "doc.read"}.AdmitRequest(ctx, p, everything)
		if c.allow != (err == nil) || err != nil && fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("%s: %v, want allowed %v", c.name, err, c.allow)
		}
	}
	h := http.Header{"Authorization": {"Bearer " + is.token(t, resource, "claude", jwt.MapClaims{"authorization_details": []any{map[string]any{"type": "doc"}}})}}
	if _, err := AgentAuth(ids, resource).Authenticate(t.Context(), kernel.Call{Header: h}); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Errorf("a token limited by authorization_details, which nothing here enforces: %v", err)
	}
}

func TestATokenForAnotherResourceOrWithoutAClientIsRefused(t *testing.T) {
	srv, is, resource := remote(t)
	mcpSrv := &httptest.Server{URL: srv.URL + "/mcp"}
	for name, tok := range map[string]string{"other audience": is.token(t, "other", "claude-desktop"), "no client": is.token(t, resource, "")} {
		if code, _ := post(t, mcpSrv, tok, call("whoami", `{}`)); code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, code)
		}
	}
}

func TestAStepUpRefusalCarriesBothChallenges(t *testing.T) {
	m := &Mux{opt: Options{Resource: &Resource{URL: "https://api.test/"}}}
	got := m.challenge(fault.New(fault.CodeStepUp, "need mfa").With("acr", "mfa"))
	if got != `Bearer error="insufficient_user_authentication", acr_values="mfa", resource_metadata="https://api.test/.well-known/oauth-protected-resource"` {
		t.Fatalf("%q", got)
	}
	if _, err := NewMux(Options{Auth: ana, Timeout: time.Second, Audit: func(context.Context, Event) {}, Resource: &Resource{URL: "/mcp"}}); err == nil {
		t.Fatal("a relative resource URL was taken")
	}
}

func TestAStepUpRefusalReachesTheClientAsA401Challenge(t *testing.T) {
	old := kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
		return kernel.WithAuthInfo(kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "ana"}), kernel.AuthInfo{AuthTime: time.Now().Add(-time.Hour)}), nil
	})
	m, err := NewMux(Options{Auth: old, Timeout: time.Second, Audit: func(context.Context, Event) {}, Resource: &Resource{URL: "https://api.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	Register(m, Tool{Name: "docs_get", Description: "Get docs.", Procedure: "/acme.Docs/Get", InputSchema: json.RawMessage(`{"type":"object"}`), Rule: kernel.Rule{MaxAge: time.Minute}}, none)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	res, err := http.Post(srv.URL, "application/json", strings.NewReader(call("docs_get", `{"id":"1"}`)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	want := `Bearer error="insufficient_user_authentication", max_age=60, resource_metadata="https://api.test/.well-known/oauth-protected-resource"`
	if res.StatusCode != http.StatusUnauthorized || res.Header.Get("WWW-Authenticate") != want {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
}

func TestAStepUpOrUnauthenticatedErrorFromTheToolStaysAToolErrorAndKeepsTheToken(t *testing.T) {
	signedIn := kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
		return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "ana"}), nil
	})
	m, err := NewMux(Options{Auth: signedIn, Timeout: time.Second, Audit: func(context.Context, Event) {}, Resource: &Resource{URL: "https://api.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, code := range map[string]string{"remote_step_up": fault.CodeStepUp, "remote_unauthenticated": fault.CodeUnauthenticated} {
		Register(m, Tool{Name: name, Description: "Call upstream.", Procedure: "/acme.Docs/" + name, InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(context.Context, *testpb.Thing) (*testpb.Docs, error) {
				return nil, fault.New(code, "the upstream refused")
			})
	}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	for _, name := range []string{"remote_step_up", "remote_unauthenticated"} {
		res, err := http.Post(srv.URL, "application/json", strings.NewReader(call(name, `{"id":"1"}`)))
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK || res.Header.Get("WWW-Authenticate") != "" || !out.Result.IsError {
			t.Fatalf("%s: %d %q isError=%v", name, res.StatusCode, res.Header.Get("WWW-Authenticate"), out.Result.IsError)
		}
	}
}
