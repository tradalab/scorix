package webauth

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

// Peer is one tunnel address, or range, and the person it belongs to. Inside a WireGuard tunnel
// a peer's address is bound to its key, so the address alone names the caller.
type Peer struct {
	From   netip.Prefix
	User   string
	Groups []string
}

// ParsePeers reads "10.8.0.2=ana:admins+devs,10.8.0.3=bo"; a bare address means that one host.
func ParsePeers(spec string) ([]Peer, error) {
	var out []Peer
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		addr, who, ok := strings.Cut(entry, "=")
		user, groups, _ := strings.Cut(who, ":")
		if !ok || user == "" {
			return nil, fmt.Errorf("webauth: SCORIX_WEB_PEERS holds %q, not <address>=<user>[:group+group]", entry)
		}
		from, err := netip.ParsePrefix(addr)
		if err != nil {
			a, aerr := netip.ParseAddr(addr)
			if aerr != nil {
				return nil, fmt.Errorf("webauth: SCORIX_WEB_PEERS holds %q, which is not an address or CIDR", addr)
			}
			from = netip.PrefixFrom(a, a.BitLen())
		}
		p := Peer{From: from.Masked(), User: user}
		if groups != "" {
			p.Groups = strings.Split(groups, "+")
		}
		out = append(out, p)
	}
	return out, nil
}

// Peers names the caller by the address its connection comes from, the most specific match
// winning; a call from no listed address is kernel.ErrNotMine. X-Forwarded-For is never read:
// behind a proxy the proxy must authenticate and pass a TrustedHeader or a signed assertion.
func Peers(peers []Peer) kernel.Authenticator {
	sorted := slices.Clone(peers)
	slices.SortStableFunc(sorted, func(a, b Peer) int { return b.From.Bits() - a.From.Bits() })
	return kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		peer, err := netip.ParseAddrPort(call.Peer)
		if err != nil {
			return nil, kernel.ErrNotMine
		}
		addr := peer.Addr().Unmap()
		for _, p := range sorted {
			if p.From.Contains(addr) {
				ctx = identity.WithGroupsFrom(ctx, SourceProxy, p.Groups)
				return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: p.User}), nil
			}
		}
		return nil, kernel.ErrNotMine
	})
}
