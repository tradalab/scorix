// Package webtoken checks the shared web token a scorix app in web mode may be given, as a
// Bearer token or in the cookie browsers kept it in before sessions.
package webtoken

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

// LegacyCookie is the cookie a browser kept the web token in before sessions.
const LegacyCookie = "scorix_token"

// Principal is the caller a request that carries the web token runs as.
var Principal = kernel.Principal{Kind: kernel.User, ID: "token"}

// Token takes a call that carries secret as a Bearer token or in the legacy cookie; a call with
// neither is kernel.ErrNotMine, and a wrong one is refused.
func Token(secret, legacyCookie string) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		got, bearer := strings.CutPrefix(call.Header.Get("Authorization"), "Bearer ")
		if !bearer {
			if c, err := (&http.Request{Header: call.Header}).Cookie(legacyCookie); err == nil {
				got = c.Value
			}
		}
		if got == "" {
			return nil, kernel.ErrNotMine
		}
		if !Equal(secret, got) {
			return nil, fault.New(fault.CodeUnauthenticated, "the web token is wrong")
		}
		return kernel.WithPrincipal(ctx, Principal), nil
	})
}

// Equal reports whether got is secret, in time that leaks neither.
func Equal(secret, got string) bool {
	a, b := sha256.Sum256([]byte(secret)), sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}
