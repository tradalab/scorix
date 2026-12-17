package txtoken

import (
	"context"
	"testing"

	"github.com/tradalab/scorix/kernel"
)

func FuzzOnlyAMintedTokenIsAdmitted(f *testing.F) {
	i, srv := issuer(f)
	good, err := i.Mint(signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"}), "people-rpc")
	if err != nil {
		f.Fatal(err)
	}
	a, err := NewAuthenticator(Authenticator{Service: asService, Audience: "people-rpc", Issuers: map[string]string{i.Issuer: srv.URL}, Client: srv.Client()})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good)
	f.Add(good[:len(good)-2] + "AA")
	f.Add("eyJhbGciOiJub25lIn0.eyJzdWIiOiJhbmEifQ.")
	f.Add("..")
	f.Fuzz(func(t *testing.T, tok string) {
		ctx, err := a.Authenticate(context.Background(), from(bff, tok))
		if err != nil || tok == "" {
			return
		}
		if tok != good {
			p, _ := kernel.PrincipalFrom(ctx)
			t.Fatalf("a token that was never minted was admitted as %+v: %q", p, tok)
		}
	})
}
