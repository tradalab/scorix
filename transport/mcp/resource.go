package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/oidc"
	"github.com/tradalab/scorix/transport/rest"
)

// Resource makes the Mux an OAuth protected resource (RFC 9728) for remote MCP clients. URL is
// the endpoint's absolute URL, the audience tokens must be issued for (RFC 8707). Scopes, which
// clients ask the authorization server for, are permission names, as AgentAuth reads a token's.
type Resource struct {
	URL                  string
	AuthorizationServers []string
	Scopes               []string
}

func (r *Resource) metadataURL() string {
	u, err := url.Parse(r.URL)
	if err != nil {
		return ""
	}
	path := u.EscapedPath()
	if path == "/" {
		path = ""
	}
	return u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource" + path
}

// MetadataPath is where Metadata must be mounted, or "" when the Mux has no Resource.
func (m *Mux) MetadataPath() string {
	if m.opt.Resource == nil {
		return ""
	}
	u, err := url.Parse(m.opt.Resource.metadataURL())
	if err != nil {
		return ""
	}
	return u.Path
}

// Metadata serves the protected resource metadata document; it needs no credential.
func (m *Mux) Metadata() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := m.opt.Resource
		if res == nil {
			http.NotFound(w, r)
			return
		}
		doc := map[string]any{
			"resource":                 res.URL,
			"authorization_servers":    res.AuthorizationServers,
			"bearer_methods_supported": []string{"header"},
		}
		if len(res.Scopes) > 0 {
			doc["scopes_supported"] = res.Scopes
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(doc)
	})
}

func (m *Mux) challenge(err error) string {
	c := rest.Challenge(err)
	if c == "" || m.opt.Resource == nil {
		return c
	}
	meta := "resource_metadata=" + strconv.Quote(m.opt.Resource.metadataURL())
	if c == "Bearer" {
		return "Bearer " + meta
	}
	return c + ", " + meta
}

// AgentAuth runs inner, an oidc.Authenticator, and accepts only tokens whose aud names resource.
// The caller becomes Principal{Agent, "mcp:<azp or client_id>"} acting for the token's user; a
// scope or scp claim limits it to the permissions named there, as kernel.WithAbilities does.
func AgentAuth(inner kernel.Authenticator, resource string) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		out, err := inner.Authenticate(ctx, call)
		if err != nil {
			return nil, err
		}
		id, ok := oidc.IdentityFrom(out)
		if !ok {
			return nil, fault.New(fault.CodeUnauthenticated, "remote MCP takes OAuth access tokens only")
		}
		aud, _ := id.Claims.GetAudience()
		if !slices.Contains(aud, resource) {
			return nil, fault.New(fault.CodeUnauthenticated, "the access token was issued for another resource")
		}
		if id.Claims["authorization_details"] != nil {
			return nil, fault.New(fault.CodeUnauthenticated, "the access token is limited by authorization_details, which this server cannot enforce")
		}
		if granted, limited := scopesOf(id.Claims); limited {
			out = kernel.WithAbilities(out, granted)
		}
		user, _ := kernel.PrincipalFrom(out)
		if user.Kind != kernel.User {
			return out, nil
		}
		client := oidc.Party(id.Claims)
		if client == "" {
			return nil, fault.New(fault.CodeUnauthenticated, "the access token names no client")
		}
		agent := kernel.Principal{Kind: kernel.Agent, ID: "mcp:" + client}
		out = kernel.WithAct(out, []kernel.Principal{user, agent})
		return kernel.WithPrincipal(out, agent), nil
	})
}

func scopesOf(claims map[string]any) (granted []string, limited bool) {
	for _, name := range []string{"scope", "scp"} {
		v, present := claims[name]
		if !present {
			continue
		}
		limited = true
		switch v := v.(type) {
		case string:
			granted = append(granted, strings.Fields(v)...)
		case []any:
			for _, s := range v {
				if s, ok := s.(string); ok {
					granted = append(granted, s)
				}
			}
		}
	}
	return slices.DeleteFunc(granted, func(s string) bool { return s == "*" }), limited
}

func absolute(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}
