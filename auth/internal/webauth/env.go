package webauth

import (
	"fmt"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webreq"
)

// FromEnv builds the authenticators SCORIX_WEB_PROXY_*, SCORIX_WEB_TRUSTED_* and SCORIX_WEB_PEERS
// configure; it returns none when none is set.
func FromEnv(getenv func(string) string) ([]kernel.Authenticator, error) {
	var out []kernel.Authenticator
	if preset := getenv("SCORIX_WEB_PROXY_PRESET"); preset != "" {
		a, err := NewProxy(Proxy{
			Preset:    preset,
			Issuer:    getenv("SCORIX_WEB_PROXY_ISSUER"),
			Audience:  getenv("SCORIX_WEB_PROXY_AUDIENCE"),
			JWKSURL:   getenv("SCORIX_WEB_PROXY_JWKS_URL"),
			Header:    getenv("SCORIX_WEB_PROXY_HEADER"),
			UserClaim: getenv("SCORIX_WEB_PROXY_USER_CLAIM"),
		})
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	trust, _, err := webreq.TrustFromEnv(getenv)
	if err != nil {
		return nil, fmt.Errorf("webauth: %w", err)
	}
	trusted := trust.Proxies()
	header := getenv("SCORIX_WEB_TRUSTED_HEADER")
	switch {
	case header != "" && trusted == nil:
		return nil, fmt.Errorf("webauth: SCORIX_WEB_TRUSTED_HEADER needs SCORIX_TRUSTED_PROXIES, the addresses allowed to send it")
	case header != "":
		out = append(out, TrustedHeader(header, trusted))
	}
	if spec := getenv("SCORIX_WEB_PEERS"); spec != "" {
		peers, err := ParsePeers(spec)
		if err != nil {
			return nil, err
		}
		for _, p := range peers {
			for _, proxy := range trusted {
				if p.From.Overlaps(proxy) {
					return nil, fmt.Errorf("webauth: SCORIX_WEB_PEERS names %s, which overlaps the trusted proxy %s, so everyone behind that proxy would sign in as %s", p.From, proxy, p.User)
				}
			}
		}
		out = append(out, Peers(peers))
	}
	return out, nil
}
