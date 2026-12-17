package webauth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/oidc"
)

const (
	// SourceLocal qualifies a group of the app's own accounts, such as an htpasswd file's.
	SourceLocal = "local"
	// SourceProxy qualifies a group a proxy assertion or SCORIX_WEB_PEERS carries.
	SourceProxy = "proxy"
)

// ParseClaimRoles reads spec, such as "admins:admin,corp|devs:editor,*:viewer", into roles by
// group; "*" is every caller and "<provider>|<group>" a group from that provider alone.
func ParseClaimRoles(spec string) (map[string][]string, error) {
	byGroup := map[string][]string{}
	for _, pair := range strings.Split(spec, ",") {
		pair = strings.TrimSpace(pair)
		cut := strings.LastIndex(pair, ":")
		if cut <= 0 || cut == len(pair)-1 {
			return nil, fmt.Errorf("webauth: SCORIX_WEB_ROLES holds %q, not [provider|]group:role", pair)
		}
		group, role := pair[:cut], pair[cut+1:]
		if q, g, qualified := strings.Cut(group, "|"); qualified && (q == "" || g == "") {
			return nil, fmt.Errorf("webauth: SCORIX_WEB_ROLES holds %q, not [provider|]group:role", pair)
		}
		if !slices.Contains(byGroup[group], role) {
			byGroup[group] = append(byGroup[group], role)
		}
	}
	return byGroup, nil
}

// Source is one OpenID Provider a group may come from: a mapping qualified with its Name, or
// with its Issuer, counts only for groups it signed in.
type Source struct{ Name, Issuer string }

// Mapping is SCORIX_WEB_ROLES resolved against the providers: roles by group whatever its
// source, and roles by source and group.
type Mapping struct {
	any      map[string][]string
	bySource map[string]map[string][]string
}

func sourceKey(issuer string) string { return strings.TrimSuffix(issuer, "/") }

// NewMapping resolves byGroup against providers. With more than one provider every mapping but
// "*" must name its provider, since a group name means nothing across identity providers.
func NewMapping(byGroup map[string][]string, providers []Source) (Mapping, error) {
	m := Mapping{any: map[string][]string{}, bySource: map[string]map[string][]string{}}
	known := map[string]string{SourceLocal: "", SourceProxy: SourceProxy}
	var errs []error
	for _, p := range providers {
		name := strings.ToLower(p.Name)
		if _, reserved := known[name]; reserved && name != "" {
			errs = append(errs, fmt.Errorf("the OIDC provider %q has a name SCORIX_WEB_ROLES keeps for %s groups; rename it", p.Name, name))
		}
		if name != "" {
			known[name] = sourceKey(p.Issuer)
		}
		known[strings.ToLower(sourceKey(p.Issuer))] = sourceKey(p.Issuer)
	}
	keys := make([]string, 0, len(byGroup))
	for k := range byGroup {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		q, group, qualified := strings.Cut(k, "|")
		if !qualified {
			if k != "*" && len(providers) > 1 {
				errs = append(errs, fmt.Errorf("SCORIX_WEB_ROLES maps group %q from any of %d OIDC providers; name one, such as %s|%s", k, len(providers), providerName(providers[0]), k))
				continue
			}
			m.any[k] = byGroup[k]
			continue
		}
		src, ok := known[strings.ToLower(sourceKey(q))]
		if !ok {
			errs = append(errs, fmt.Errorf("SCORIX_WEB_ROLES names %q, which is no OIDC provider's name or issuer, nor %s or %s", q, SourceLocal, SourceProxy))
			continue
		}
		if m.bySource[src] == nil {
			m.bySource[src] = map[string][]string{}
		}
		m.bySource[src][group] = append(m.bySource[src][group], byGroup[k]...)
	}
	return m, errors.Join(errs...)
}

func providerName(p Source) string {
	if p.Name != "" {
		return strings.ToLower(p.Name)
	}
	return sourceKey(p.Issuer)
}

// ClaimRoles is the roles m gives the caller in ctx: its groups from peers, a session or the
// proxy's claim at claim ("groups" if empty), each from where it came, then "*".
func ClaimRoles(ctx context.Context, m Mapping, claim string) []string {
	if claim == "" {
		claim = "groups"
	}
	type sourced struct{ source, group string }
	var held []sourced
	session := sourceKey(identity.GroupSourceFrom(ctx))
	for _, g := range identity.GroupsFrom(ctx) {
		held = append(held, sourced{session, g})
	}
	stars := []sourced{{session, "*"}}
	if id, ok := oidc.IdentityFrom(ctx); ok {
		for _, g := range oidc.ClaimStrings(id.Claims, claim) {
			held = append(held, sourced{SourceProxy, g})
		}
		stars = append(stars, sourced{SourceProxy, "*"})
	}
	var out []string
	for _, h := range append(held, stars...) {
		for _, r := range append(slices.Clone(m.any[h.group]), m.bySource[h.source][h.group]...) {
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	return out
}
