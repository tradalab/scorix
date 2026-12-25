package password_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity/password"
)

func TestACommonPasswordIsRefused(t *testing.T) {
	for _, pw := range []string{"password", "12345678", "iloveyou", "football"} {
		if err := password.Check(pw, password.Policy{}); !errors.Is(err, password.ErrCommon) {
			t.Errorf("Check(%q) = %v, want ErrCommon", pw, err)
		}
	}
	if err := password.Check("password", password.Policy{AllowCommon: true}); err != nil {
		t.Fatalf("Check with AllowCommon = %v, want nil", err)
	}
}

func TestTheCommonListIsMatchedExactlyAsReceived(t *testing.T) {
	for _, pw := range []string{"PASSWORD", "Password", " password", "password "} {
		if err := password.Check(pw, password.Policy{}); err != nil {
			t.Errorf("Check(%q) = %v, want nil: the list is matched case-sensitively and untrimmed", pw, err)
		}
	}
}

func TestASixtyFourCharacterPasswordIsAccepted(t *testing.T) {
	pw := strings.Repeat("aB3$", 16)
	if err := password.Check(pw, password.Policy{Max: 20}); err != nil {
		t.Fatalf("Check(64 chars, Max 20) = %v, want nil: Max never goes under 64", err)
	}
	if err := password.Check(strings.Repeat("x", 128)+"yz", password.Policy{}); !errors.Is(err, password.ErrTooLong) || !strings.Contains(err.Error(), "128") {
		t.Fatalf("Check(130 chars) = %v, want ErrTooLong naming 128", err)
	}
}

func TestAShortPasswordIsRefusedWithTheMinimum(t *testing.T) {
	err := password.Check("Zq7!kp", password.Policy{})
	if !errors.Is(err, password.ErrTooShort) || !strings.Contains(err.Error(), "8") {
		t.Fatalf("Check(6 chars) = %v, want ErrTooShort naming 8", err)
	}
	if err := password.Check("ĐàLạtĐẹpQuá", password.Policy{Min: 11}); err != nil {
		t.Fatalf("Check(11 runes) = %v: length counts characters, not bytes", err)
	}
}

func TestNoCompositionRuleApplies(t *testing.T) {
	if err := password.Check("lowercaseonlywords", password.Policy{}); err != nil {
		t.Fatalf("Check(lowercase only) = %v, want nil", err)
	}
}

func TestAPasswordEqualToTheLoginIsRefused(t *testing.T) {
	if err := password.Check("ana.nguyen", password.Policy{}, "ana.nguyen"); !errors.Is(err, password.ErrPersonal) {
		t.Fatalf("Check(login) = %v, want ErrPersonal", err)
	}
	if err := password.Check("ana.nguyen", password.Policy{}, "", "bo.tran"); err != nil {
		t.Fatalf("Check(other login) = %v, want nil", err)
	}
}

func TestTheCommonListCarriesItsLicense(t *testing.T) {
	if !strings.Contains(password.CommonNotice, "MIT License") || !strings.Contains(password.CommonNotice, "Daniel Miessler") {
		t.Fatalf("CommonNotice = %q", password.CommonNotice)
	}
}

func TestAPasswordMadeOnlyOfContextWordsIsRefused(t *testing.T) {
	p := password.Policy{Words: []string{"Redis Hub", "redishub", "Tradalab", "vi"}}
	personal := []string{"ana.tran", "ana@example.com", "Ana Trần"}
	for _, pw := range []string{"redishub-redishub", "RedisHub2026!2026", "tradalab_ana_2026", "HubRedis__0000001", "Ana.Trần.Ana.Trần", "ana@example.com1"} {
		if err := password.Check(pw, p, personal...); !errors.Is(err, password.ErrPersonal) {
			t.Errorf("%q: %v, want ErrPersonal", pw, err)
		}
	}
	for _, pw := range []string{"redishub is my favourite", "hub of quiet mornings", "vivivivivivivivi", "8361 5520 9917 4406"} {
		if err := password.Check(pw, p, personal...); err != nil {
			t.Errorf("%q: %v, want it accepted", pw, err)
		}
	}
}
