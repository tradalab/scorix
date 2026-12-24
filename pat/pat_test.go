package pat

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

type store struct {
	grants map[[32]byte]Grant
	used   int
	fail   error
}

func (s *store) Lookup(_ context.Context, h [32]byte) (Grant, error) {
	if s.fail != nil {
		return Grant{}, s.fail
	}
	g, ok := s.grants[h]
	if !ok {
		return Grant{}, ErrUnknown
	}
	return g, nil
}

func (s *store) Used(context.Context, [32]byte, time.Time) { s.used++ }

func call(token string) kernel.Call {
	return kernel.Call{Header: http.Header{"Authorization": {"Bearer " + token}}}
}

func TestATokenHasTheScannableShapeAndItsChecksumCatchesATypo(t *testing.T) {
	tok, h, err := New("tdl")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^tdl_[0-9A-Za-z]{43}_[0-9A-Za-z]{6}$`).MatchString(tok) || h != Hash(tok) {
		t.Fatalf("token %q", tok)
	}
	if !Valid("tdl", tok) {
		t.Fatal("a fresh token is not valid")
	}
	typo := []byte(tok)
	typo[10] = map[bool]byte{true: 'b', false: 'a'}[typo[10] == 'a']
	for _, bad := range []string{string(typo), "xyz" + tok[3:], tok[:len(tok)-1], tok + "x"} {
		if Valid("tdl", bad) {
			t.Fatalf("%q passed", bad)
		}
	}
	if _, _, err := New("Bad_Prefix"); err == nil {
		t.Fatal("a prefix with _ was taken")
	}
}

func TestTheAuthenticatorNamesTheOwnerAndRefusesEveryBadToken(t *testing.T) {
	tok, h, _ := New("tdl")
	expired, eh, _ := New("tdl")
	unknown, _, _ := New("tdl")
	now := time.Unix(1_000_000, 0)
	s := &store{grants: map[[32]byte]Grant{
		h:  {Principal: kernel.Principal{Kind: kernel.User, ID: "ana"}, Scopes: []string{"read"}},
		eh: {Principal: kernel.Principal{Kind: kernel.User, ID: "bo"}, Expires: now},
	}}
	a := Authenticator{Prefix: "tdl", Store: s, now: func() time.Time { return now }}
	ctx, err := a.Authenticate(context.Background(), call(tok))
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := kernel.PrincipalFrom(ctx); p.ID != "ana" || s.used != 1 {
		t.Fatalf("principal %v, used %d", p, s.used)
	}
	if sc, ok := ScopesFrom(ctx); !ok || len(sc) != 1 {
		t.Fatalf("scopes %v", sc)
	}
	for name, token := range map[string]string{"expired": expired, "unknown": unknown, "typo": typoAt(tok, 20)} {
		if _, err := a.Authenticate(context.Background(), call(token)); fault.CodeOf(err) != fault.CodeUnauthenticated {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := a.Authenticate(context.Background(), call("eyJhbGciOi.jwt")); !errors.Is(err, kernel.ErrNotMine) {
		t.Fatalf("a JWT was not left to the next authenticator: %v", err)
	}
	s.fail = errors.New("db down")
	if _, err := a.Authenticate(context.Background(), call(tok)); fault.CodeOf(err) != fault.CodeUnavailable {
		t.Fatalf("store failure gave %v", err)
	}
}

func TestValidRefusesATokenWithoutThePrefixOrWithAShortBodyEvenWithARightChecksum(t *testing.T) {
	body := strings.Repeat("a", 43)
	if Valid("scx", body+"_"+checksum("scx_"+body)) {
		t.Fatal("a token without its prefix passed")
	}
	short := strings.Repeat("a", 42)
	if Valid("scx", "scx_"+short+"_"+checksum("scx_"+short)) {
		t.Fatal("a token with a 42 character body passed")
	}
}

// typoAt changes the character at i to a different one. Always writing '0' left
// the token unchanged whenever it already had a '0' there - one run in 62.
func typoAt(tok string, i int) string {
	c := byte('0')
	if tok[i] == c {
		c = '1'
	}
	return tok[:i] + string(c) + tok[i+1:]
}
