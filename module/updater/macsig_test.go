package updater

import (
	"errors"
	"strings"
	"testing"

	"github.com/tradalab/scorix/internal/macsig"
)

func TestTrustMacUpdate(t *testing.T) {
	adhoc := macsig.Info{Kind: macsig.Adhoc, Identifier: "vn.example.app"}
	self := macsig.Info{Kind: macsig.Certificate, Identifier: "vn.example.app", Authorities: []string{"Example Code Signing"}}
	devID := macsig.Info{Kind: macsig.DeveloperID, Identifier: "vn.example.app", TeamID: "T", Authorities: []string{"Developer ID Application: Example (T)"}}
	otherDevID := macsig.Info{Kind: macsig.DeveloperID, Identifier: "vn.other.app", TeamID: "U"}
	linker := macsig.Info{Kind: macsig.Adhoc, Identifier: "a.out", LinkerSigned: true}
	mismatch := errors.New("requirement not satisfied")

	cases := []struct {
		name      string
		cur, next macsig.Info
		satisfies error
		ok        bool
	}{
		{"adhoc to adhoc", adhoc, adhoc, errNotChecked, true},
		{"adhoc to self-signed", adhoc, self, errNotChecked, true},
		{"adhoc to unsealed", adhoc, linker, errNotChecked, false},
		{"self-signed, same certificate", self, self, nil, true},
		{"self-signed to adhoc", self, adhoc, mismatch, false},
		{"self-signed to another certificate", self, macsig.Info{Kind: macsig.Certificate, Identifier: "vn.example.app"}, mismatch, false},
		{"self-signed up to developer id", self, devID, mismatch, true},
		{"self-signed up to another app's developer id", self, otherDevID, mismatch, false},
		{"developer id, same team", devID, devID, nil, true},
		{"developer id to another team", devID, otherDevID, mismatch, false},
		{"developer id down to self-signed", devID, self, mismatch, false},
		{"developer id to unsigned", devID, macsig.Info{Kind: macsig.Unsigned}, mismatch, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := trustMacUpdate(c.cur, c.next, c.satisfies)
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok=%v", err, c.ok)
			}
			if err != nil && c.satisfies == mismatch && !strings.Contains(err.Error(), "same identity") && c.next.Kind != macsig.Unsigned {
				t.Fatalf("a refusal should say why: %v", err)
			}
		})
	}
}
