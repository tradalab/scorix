package totp_test

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity/totp"
)

var rfcKey = []byte("12345678901234567890")

func TestRFC6238AppendixBSHA1Vectors(t *testing.T) {
	vectors := []struct {
		unix int64
		step uint64
		code string
	}{
		{59, 0x0000000000000001, "94287082"},
		{1111111109, 0x00000000023523EC, "07081804"},
		{1111111111, 0x00000000023523ED, "14050471"},
		{1234567890, 0x000000000273EF07, "89005924"},
		{2000000000, 0x0000000003F940AA, "69279037"},
		{20000000000, 0x0000000027BC86AA, "65353130"},
	}
	for _, v := range vectors {
		at := time.Unix(v.unix, 0)
		if got := totp.Step(at); uint64(got) != v.step {
			t.Errorf("Step(%d) = %x, want %x", v.unix, got, v.step)
		}
		if got := totp.HOTP(rfcKey, v.step, 8); got != v.code {
			t.Errorf("HOTP at %d = %s, want %s", v.unix, got, v.code)
		}
		six := v.code[2:]
		if got := totp.Code(rfcKey, at); got != six {
			t.Errorf("Code at %d = %s, want %s", v.unix, got, six)
		}
		step, ok := totp.Verify(rfcKey, six, at, 0)
		if !ok || uint64(step) != v.step {
			t.Errorf("Verify(%s at %d) = %d %v, want %d true", six, v.unix, step, ok, v.step)
		}
	}
}

func TestACodeIsRefusedOnceItsStepIsUsed(t *testing.T) {
	now := time.Unix(1234567890, 0)
	code := totp.Code(rfcKey, now)
	step, ok := totp.Verify(rfcKey, code, now, 0)
	if !ok {
		t.Fatal("the fresh code was refused")
	}
	if _, ok := totp.Verify(rfcKey, code, now, step); ok {
		t.Fatal("the same code was accepted a second time")
	}
	if _, ok := totp.Verify(rfcKey, totp.Code(rfcKey, now.Add(-totp.Period)), now, step); ok {
		t.Fatal("an older step's code was accepted after a newer step was used")
	}
	next, ok := totp.Verify(rfcKey, totp.Code(rfcKey, now.Add(totp.Period)), now.Add(totp.Period), step)
	if !ok || next != step+1 {
		t.Fatalf("the next step's code = %d %v, want %d true", next, ok, step+1)
	}
}

func TestACodeIsAcceptedOneStepEitherSideAndNoFurther(t *testing.T) {
	now := time.Unix(2000000000, 0)
	cur := totp.Step(now)
	for _, d := range []int64{-1, 0, 1} {
		at := now.Add(time.Duration(d) * totp.Period)
		step, ok := totp.Verify(rfcKey, totp.Code(rfcKey, at), now, 0)
		if !ok || step != cur+d {
			t.Errorf("a code %d steps off = %d %v, want %d true", d, step, ok, cur+d)
		}
	}
	for _, d := range []int64{-3, -2, 2, 3} {
		at := now.Add(time.Duration(d) * totp.Period)
		if _, ok := totp.Verify(rfcKey, totp.Code(rfcKey, at), now, 0); ok {
			t.Errorf("a code %d steps off was accepted", d)
		}
	}
}

func TestVerifyTakesOnlySixDigits(t *testing.T) {
	now := time.Unix(1111111111, 0)
	code := totp.Code(rfcKey, now)
	if _, ok := totp.Verify(rfcKey, code[:3]+" "+code[3:], now, 0); !ok {
		t.Error("a code typed with a space in the middle was refused")
	}
	for _, bad := range []string{"", code[:5], code + "0", "14050471", "abcdef", "-05047", "１４０５０４"} {
		if _, ok := totp.Verify(rfcKey, bad, now, 0); ok {
			t.Errorf("Verify accepted %q", bad)
		}
	}
}

func TestANewSecretIsTwentyRandomBytes(t *testing.T) {
	a, err := totp.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	b, err := totp.NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != totp.SecretSize || bytes.Equal(a, b) {
		t.Fatalf("secrets %x and %x, want two different %d byte ones", a, b, totp.SecretSize)
	}
	got, err := totp.Decode(strings.ToLower(totp.Encode(a)))
	if err != nil || !bytes.Equal(got, a) {
		t.Fatalf("Decode(Encode) = %x %v, want %x", got, err, a)
	}
}

func TestTheKeyURIFollowsTheAuthenticatorFormat(t *testing.T) {
	secret := []byte{'H', 'e', 'l', 'l', 'o', '!', 0xDE, 0xAD, 0xBE, 0xEF}
	got, err := totp.URI("Example", "alice@google.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if want := "otpauth://totp/Example:alice%40google.com?secret=JBSWY3DPEHPK3PXP&issuer=Example"; got != want {
		t.Fatalf("URI = %s, want %s", got, want)
	}
	got, err = totp.URI("ACME Co&x=y", "john doe", secret)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/ACME Co&x=y:john doe" {
		t.Fatalf("URI %s parses to %s %s %q", got, u.Scheme, u.Host, u.Path)
	}
	q := u.Query()
	if q.Get("issuer") != "ACME Co&x=y" || q.Get("secret") != "JBSWY3DPEHPK3PXP" || len(q) != 2 || strings.Contains(got, "+") {
		t.Fatalf("URI %s has query %v", got, q)
	}
	for _, bad := range [][2]string{{"", "ana"}, {"Example", ""}, {"Ex:ample", "ana"}, {"Example", "a:na"}} {
		if _, err := totp.URI(bad[0], bad[1], secret); err == nil {
			t.Errorf("URI(%q, %q) was accepted", bad[0], bad[1])
		}
	}
}

func FuzzVerifyAcceptsOnlyTheCurrentCodes(f *testing.F) {
	now := time.Unix(1234567890, 0)
	for _, seed := range []string{"", "000000", "890059", totp.Code(rfcKey, now), "89 0059", "\x00\x00\x00\x00\x00\x00", "٨٩٠٠٥٩"} {
		f.Add(seed)
	}
	valid := map[string]bool{}
	for d := -1; d <= 1; d++ {
		valid[totp.Code(rfcKey, now.Add(time.Duration(d)*totp.Period))] = true
	}
	f.Fuzz(func(t *testing.T, code string) {
		_, ok := totp.Verify(rfcKey, code, now, 0)
		if ok != valid[strings.ReplaceAll(code, " ", "")] {
			t.Fatalf("Verify(%q) = %v", code, ok)
		}
	})
}
