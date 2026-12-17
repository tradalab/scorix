package web

import (
	"net/http"
	"net/netip"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/webreq"
)

// ClientIP names the address a request really came from, for throttling and audit only: it
// never authenticates. It is the address web mode saw; a request that did not come through web
// mode is read as webreq reads one behind Proxies.
type ClientIP struct {
	Proxies []netip.Prefix
}

// Of is the client address of r, without a port.
func (c ClientIP) Of(r *http.Request) string {
	return webreq.TrustOf(c.Proxies).Of(r).ClientIP
}

func (s *Server) ipKey(r *http.Request) string {
	return identity.IPKey(s.opts.ClientIP.Of(r))
}
