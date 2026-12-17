package passkey_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/passkey"
)

const (
	origin = "https://app.example"
	rpID   = "app.example"

	flagUP = 0x01
	flagUV = 0x04
	flagAT = 0x40
)

type authenticator struct {
	key    *ecdsa.PrivateKey
	id     []byte
	userID string
	origin string
	count  uint32
	verify bool
	attach string
}

func newAuthenticator(t *testing.T) *authenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &authenticator{key: key, id: id, origin: origin, verify: true}
}

func cborHead(major byte, n uint64) []byte {
	m := major << 5
	switch {
	case n < 24:
		return []byte{m | byte(n)}
	case n < 1<<8:
		return []byte{m | 24, byte(n)}
	default:
		return binary.BigEndian.AppendUint16([]byte{m | 25}, uint16(n))
	}
}

func cborInt(n int) []byte {
	if n < 0 {
		return cborHead(1, uint64(-1-n))
	}
	return cborHead(0, uint64(n))
}

func cborBytes(b []byte) []byte { return append(cborHead(2, uint64(len(b))), b...) }

func cborText(s string) []byte { return append(cborHead(3, uint64(len(s))), s...) }

func (a *authenticator) coseKey() []byte {
	x, y := make([]byte, 32), make([]byte, 32)
	a.key.X.FillBytes(x)
	a.key.Y.FillBytes(y)
	out := cborHead(5, 5)
	out = append(append(out, cborInt(1)...), cborInt(2)...)
	out = append(append(out, cborInt(3)...), cborInt(-7)...)
	out = append(append(out, cborInt(-1)...), cborInt(1)...)
	out = append(append(out, cborInt(-2)...), cborBytes(x)...)
	return append(append(out, cborInt(-3)...), cborBytes(y)...)
}

func (a *authenticator) authData(extra byte, attested []byte) []byte {
	rp := sha256.Sum256([]byte(rpID))
	f := byte(flagUP)
	if a.verify {
		f |= flagUV
	}
	out := append(rp[:], f|extra)
	out = binary.BigEndian.AppendUint32(out, a.count)
	return append(out, attested...)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (a *authenticator) clientData(typ, challenge string) []byte {
	raw, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": a.origin, "crossOrigin": false})
	return raw
}

type options struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
		UserVerification   string `json:"userVerification"`
		ExcludeCredentials []struct {
			ID string `json:"id"`
		} `json:"excludeCredentials"`
		AllowCredentials []struct {
			ID string `json:"id"`
		} `json:"allowCredentials"`
	} `json:"publicKey"`
}

func parse(t *testing.T, raw []byte) options {
	t.Helper()
	var o options
	if err := json.Unmarshal(raw, &o); err != nil || o.PublicKey.Challenge == "" {
		t.Fatalf("options %s: %v", raw, err)
	}
	return o
}

func (a *authenticator) create(t *testing.T, raw []byte) []byte {
	t.Helper()
	o := parse(t, raw)
	user, err := base64.RawURLEncoding.DecodeString(o.PublicKey.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.userID = string(user)
	attested := binary.BigEndian.AppendUint16(make([]byte, 16), uint16(len(a.id)))
	attested = append(append(attested, a.id...), a.coseKey()...)
	att := cborHead(5, 3)
	att = append(append(att, cborText("fmt")...), cborText("none")...)
	att = append(append(att, cborText("attStmt")...), cborHead(5, 0)...)
	att = append(append(att, cborText("authData")...), cborBytes(a.authData(flagAT, attested))...)
	reply := map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64(a.clientData("webauthn.create", o.PublicKey.Challenge)),
			"attestationObject": b64(att),
			"transports":        []string{"usb", "nfc"},
		},
	}
	if a.attach != "" {
		reply["authenticatorAttachment"] = a.attach
	}
	out, _ := json.Marshal(reply)
	return out
}

func (a *authenticator) get(t *testing.T, raw []byte) []byte {
	t.Helper()
	o := parse(t, raw)
	data := a.authData(0, nil)
	client := a.clientData("webauthn.get", o.PublicKey.Challenge)
	clientSum := sha256.Sum256(client)
	sum := sha256.Sum256(append(append([]byte{}, data...), clientSum[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64(client),
			"authenticatorData": b64(data),
			"signature":         b64(sig),
			"userHandle":        b64([]byte(a.userID)),
		},
	})
	return out
}

func rp(t *testing.T) *passkey.RP {
	t.Helper()
	r, err := passkey.New(passkey.Config{Origins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var ana = identity.User{ID: "u-ana", Login: "ana", Name: "Ana"}

func register(t *testing.T, r *passkey.RP, a *authenticator, have ...identity.Passkey) identity.Passkey {
	t.Helper()
	opts, state, err := r.BeginRegistration(ana, have)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.FinishRegistration(ana, state, a.create(t, opts))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func owner(u identity.User, have ...identity.Passkey) identity.PasskeyOwner {
	return func(_ context.Context, rawID, _ []byte) (identity.User, []identity.Passkey, error) {
		for _, p := range have {
			if bytes.Equal(p.CredentialID, rawID) {
				return u, have, nil
			}
		}
		return identity.User{}, nil, identity.ErrNoPasskey
	}
}

func TestNewNamesTheOriginItRefuses(t *testing.T) {
	for _, c := range []struct {
		cfg  passkey.Config
		want string
	}{
		{passkey.Config{}, "no origin"},
		{passkey.Config{Origins: []string{"app.example"}}, `"app.example"`},
		{passkey.Config{Origins: []string{"https://app.example/path"}}, "scheme://host"},
		{passkey.Config{RPID: "other.example", Origins: []string{origin}}, "relying party id"},
	} {
		if _, err := passkey.New(c.cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v; want an error naming %s", c.cfg, err, c.want)
		}
	}
	if _, err := passkey.New(passkey.Config{RPID: rpID, Origins: []string{"https://login.app.example"}}); err != nil {
		t.Errorf("a subdomain origin: %v", err)
	}
}

func TestARegisteredPasskeySignsInWithoutAUserName(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	a.attach = "cross-platform"
	p := register(t, r, a)
	if p.UserID != ana.ID || !bytes.Equal(p.CredentialID, a.id) || len(p.PublicKey) == 0 || p.Attachment != "cross-platform" ||
		strings.Join(p.Transports, ",") != "usb,nfc" || p.AAGUID != nil {
		t.Fatalf("registered %+v", p)
	}
	opts, state, err := r.BeginLogin("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if o := parse(t, opts); o.PublicKey.UserVerification != "required" || len(o.PublicKey.AllowCredentials) != 0 {
		t.Fatalf("a sign-in without a user name asked %+v; want any passkey with user verification", o.PublicKey)
	}
	a.count = 1
	got, err := r.FinishLogin(context.Background(), state, a.get(t, opts), owner(ana, p))
	if err != nil {
		t.Fatal(err)
	}
	if got.User.ID != ana.ID || !got.UserVerified || got.Cloned || got.Passkey.SignCount != 1 {
		t.Fatalf("signed in as %+v", got)
	}
}

func TestRegistrationExcludesThePasskeysTheUserHas(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	p := register(t, r, a)
	opts, _, err := r.BeginRegistration(ana, []identity.Passkey{p})
	if err != nil {
		t.Fatal(err)
	}
	o := parse(t, opts)
	if len(o.PublicKey.ExcludeCredentials) != 1 || o.PublicKey.ExcludeCredentials[0].ID != b64(p.CredentialID) {
		t.Fatalf("excluded %+v; want the passkey ana has", o.PublicKey.ExcludeCredentials)
	}
}

func TestAnAnswerFromAnotherOriginIsRefused(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	a.origin = "https://evil.example"
	opts, state, err := r.BeginRegistration(ana, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.FinishRegistration(ana, state, a.create(t, opts)); !errors.Is(err, identity.ErrPasskeyRefused) {
		t.Fatalf("a registration from another origin: %v", err)
	}
}

func TestATamperedSignatureIsRefused(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	p := register(t, r, a)
	opts, state, err := r.BeginLogin("", nil)
	if err != nil {
		t.Fatal(err)
	}
	other := newAuthenticator(t)
	other.id, other.userID = a.id, a.userID
	if _, err := r.FinishLogin(context.Background(), state, other.get(t, opts), owner(ana, p)); !errors.Is(err, identity.ErrPasskeyRefused) {
		t.Fatalf("an answer signed by another key: %v", err)
	}
}

func TestASignCountThatGoesBackIsReportedAsCloned(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	p := register(t, r, a)
	p.SignCount = 9
	opts, state, err := r.BeginLogin("", nil)
	if err != nil {
		t.Fatal(err)
	}
	a.count = 4
	got, err := r.FinishLogin(context.Background(), state, a.get(t, opts), owner(ana, p))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Cloned {
		t.Fatal("a sign count of 4 after 9 was not reported as a clone")
	}
}

func TestASecondFactorAsksForTheUsersPasskeysAndRefusesAnotherUsers(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	p := register(t, r, a)
	opts, state, err := r.BeginLogin("u-bo", []identity.Passkey{{UserID: "u-bo", CredentialID: []byte("bo-key")}})
	if err != nil {
		t.Fatal(err)
	}
	if o := parse(t, opts); len(o.PublicKey.AllowCredentials) != 1 || o.PublicKey.AllowCredentials[0].ID != b64([]byte("bo-key")) {
		t.Fatalf("a second factor for bo allowed %+v", o.PublicKey.AllowCredentials)
	}
	if _, err := r.FinishLogin(context.Background(), state, a.get(t, opts), owner(ana, p)); !errors.Is(err, identity.ErrPasskeyRefused) {
		t.Fatalf("ana's passkey for bo's second factor: %v", err)
	}
}

func TestAConfirmationWithoutUserVerificationIsRefused(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	p := register(t, r, a)
	opts, state, err := r.BeginVerify(ana.ID, []identity.Passkey{p})
	if err != nil {
		t.Fatal(err)
	}
	if o := parse(t, opts); o.PublicKey.UserVerification != "required" {
		t.Fatalf("a confirmation asked user verification %q", o.PublicKey.UserVerification)
	}
	a.verify = false
	if _, err := r.FinishLogin(context.Background(), state, a.get(t, opts), owner(ana, p)); !errors.Is(err, identity.ErrPasskeyRefused) {
		t.Fatalf("a confirmation without user verification: %v", err)
	}
}

func TestALookupFailureIsNotDressedUpAsARefusal(t *testing.T) {
	r, a := rp(t), newAuthenticator(t)
	register(t, r, a)
	opts, state, err := r.BeginLogin("", nil)
	if err != nil {
		t.Fatal(err)
	}
	down := errors.New("the database is down")
	broken := func(context.Context, []byte, []byte) (identity.User, []identity.Passkey, error) {
		return identity.User{}, nil, down
	}
	if _, err := r.FinishLogin(context.Background(), state, a.get(t, opts), broken); !errors.Is(err, down) || errors.Is(err, identity.ErrPasskeyRefused) {
		t.Fatalf("a failed lookup came back as %v", err)
	}
}
