package identity_test

import (
	"go/build"
	"slices"
	"strings"
	"testing"
)

func TestIdentityHoldsPortsAndImportsNoAdapter(t *testing.T) {
	p, err := build.Default.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	banned := []string{
		"net/http",
		"google.golang.org/protobuf/encoding/protojson",
		"github.com/golang-jwt/jwt/v5",
		"github.com/tradalab/scorix/webhook",
		"github.com/go-webauthn/webauthn",
		"github.com/jmoiron/sqlx",
	}
	for _, imp := range p.Imports {
		if slices.Contains(banned, imp) || strings.HasPrefix(imp, "github.com/go-webauthn/") {
			t.Errorf("identity imports %s; transport, encoding and delivery belong to identity/events, identity/auditlog or an adapter", imp)
		}
		if rest, ok := strings.CutPrefix(imp, "github.com/tradalab/scorix/auth/identity/"); ok && rest != "password" && rest != "totp" {
			t.Errorf("identity imports its adapter identity/%s; adapters import the ports, not the other way", rest)
		}
	}
}
