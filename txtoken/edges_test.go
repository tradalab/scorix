package txtoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/kernel"
)

func forge(t *testing.T, i *Issuer, extra jwt.MapClaims) string {
	t.Helper()
	c := jwt.MapClaims{"iss": i.Issuer, "aud": "people-rpc", "sub": "ana", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "txn": "t1", "scope": "/people.v1.People/Get", "req_wl": "bff"}
	for k, v := range extra {
		c[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, c)
	tok.Header["kid"] = i.KeyID
	tok.Header["typ"] = "txntoken+jwt"
	s, err := tok.SignedString(i.Key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAnAgentSubjectKeepsItsKindAndTheSignInMethodsCross(t *testing.T) {
	i, srv := issuer(t)
	bot := kernel.Principal{Kind: kernel.Agent, ID: "mcp:claude"}
	ctx := kernel.WithAuthInfo(kernel.WithPrincipal(context.Background(), bot), kernel.AuthInfo{Amr: []string{"pwd", "otp"}})
	tok, err := i.Mint(ctx, "people-rpc")
	if err != nil {
		t.Fatal(err)
	}
	got, err := receiver(t, i, srv).Authenticate(context.Background(), from(bff, tok))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := kernel.AuthInfoFrom(got)
	if p, _ := kernel.PrincipalFrom(got); p != bot || len(info.Amr) != 2 {
		t.Fatalf("principal %+v amr %v", p, info.Amr)
	}
}

func TestASignedTokenNamingAServiceOrABadActChainIsRefused(t *testing.T) {
	i, srv := issuer(t)
	r := receiver(t, i, srv)
	deep := map[string]any{"sub": "a0"}
	for n := 1; n < 12; n++ {
		deep = map[string]any{"sub": "a", "act": deep}
	}
	for name, extra := range map[string]jwt.MapClaims{
		"service subject":   {"tctx": map[string]any{"sub_kind": "service"}},
		"no txn":            {"txn": ""},
		"no scope":          {"scope": nil},
		"no req_wl":         {"req_wl": 7},
		"actor with no sub": {"act": map[string]any{"kind": "agent"}},
		"act not an object": {"act": "mcp:claude"},
		"act ten deep":      {"act": deep},
	} {
		if _, err := r.Authenticate(context.Background(), from(bff, forge(t, i, extra))); !unauthenticated(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := r.Authenticate(context.Background(), from(bff, forge(t, i, jwt.MapClaims{"act": map[string]any{"sub": "mcp:claude", "kind": "agent"}}))); err != nil {
		t.Fatalf("a good act chain: %v", err)
	}
}

func TestMintAndLoadKeyTakeOnlyP256(t *testing.T) {
	k384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	ctx := kernel.WithPrincipal(context.Background(), kernel.Principal{Kind: kernel.User, ID: "ana"})
	if _, err := (&Issuer{Key: k384, Issuer: "x"}).Mint(ctx, "a"); err == nil {
		t.Error("minted with a P-384 key")
	}
	if _, err := (&Issuer{Issuer: "x"}).Mint(ctx, "a"); err == nil {
		t.Error("minted with no key")
	}
	der, _ := x509.MarshalECPrivateKey(k384)
	if _, err := LoadKey(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})); err == nil {
		t.Error("loaded a P-384 key")
	}
	if _, err := LoadKey([]byte("not pem")); err == nil {
		t.Error("loaded garbage")
	}
	k256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ = x509.MarshalECPrivateKey(k256)
	if _, err := LoadKey(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})); err != nil {
		t.Fatal(err)
	}
}

func TestASignedInCallWhoseTokenCannotBeMintedIsRefusedNotSentAsTheService(t *testing.T) {
	i, srv := issuer(t)
	r := receiver(t, i, srv)
	broken := &Issuer{Issuer: i.Issuer, KeyID: i.KeyID}
	h := http.Header{}
	broken.ClientHeader("people-rpc")(signedIn(kernel.Principal{Kind: kernel.User, ID: "ana"}), h)
	call := kernel.Call{Header: h}
	call.Header.Set("X-Test-Caller", bff)
	if ctx, err := r.Authenticate(context.Background(), call); !unauthenticated(err) {
		p, _ := kernel.PrincipalFrom(ctx)
		t.Fatalf("a call for ana that lost its token went on as %+v, %v", p, err)
	}
}
