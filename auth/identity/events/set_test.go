package events_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/kernel"
)

type pushedSET struct {
	contentType, accept string
	header              map[string]any
	claims              jwt.MapClaims
}

func setReceiver(t *testing.T, key *ecdsa.PrivateKey) (string, <-chan pushedSET) {
	t.Helper()
	got := make(chan pushedSET, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		claims := jwt.MapClaims{}
		tok, err := jwt.ParseWithClaims(string(raw), claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
			jwt.WithValidMethods([]string{"ES256"}), jwt.WithAudience("https://receiver.example"), jwt.WithIssuer("https://app.example"))
		if err != nil {
			t.Errorf("an unverifiable SET: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got <- pushedSET{r.Header.Get("Content-Type"), r.Header.Get("Accept"), tok.Header, claims}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, got
}

func setSigner(t *testing.T) (events.SETSigner, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return events.SETSigner{Issuer: "https://app.example", Audience: []string{"https://receiver.example"}, Method: jwt.SigningMethodES256, Key: key, KeyID: "k1"}, key
}

func TestASessionRevocationIsSentAsACAEPSessionRevokedSET(t *testing.T) {
	signer, key := setSigner(t)
	url, got := setReceiver(t, key)
	at := time.Unix(1_800_000_000, 0)
	s := &events.SETSender{URL: url, Signer: signer}
	err := s.Send(context.Background(), identity.Event{
		Type: identity.EventSessionRevoked, Actor: kernel.Principal{Kind: kernel.User, ID: "admin-1"}, User: "u-1", At: at,
		Data: map[string]any{"session": "h-9", "reason": "admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := <-got
	if p.contentType != "application/secevent+jwt" || p.accept != "application/json" {
		t.Fatalf("pushed as %q accepting %q", p.contentType, p.accept)
	}
	if p.header["typ"] != "secevent+jwt" || p.header["kid"] != "k1" {
		t.Fatalf("header %v", p.header)
	}
	if _, has := p.claims["sub"]; has {
		t.Fatal("a SET carries sub; the subject belongs in sub_id")
	}
	if _, has := p.claims["exp"]; has {
		t.Fatal("a SET carries exp")
	}
	if p.claims["jti"] == "" || p.claims["txn"] != p.claims["jti"] {
		t.Fatalf("jti %v txn %v", p.claims["jti"], p.claims["txn"])
	}
	sub, _ := p.claims["sub_id"].(map[string]any)
	user, _ := sub["user"].(map[string]any)
	session, _ := sub["session"].(map[string]any)
	if sub["format"] != "complex" || user["format"] != "iss_sub" || user["iss"] != "https://app.example" || user["sub"] != "u-1" ||
		session["format"] != "opaque" || session["id"] != "h-9" {
		t.Fatalf("sub_id %v", sub)
	}
	events, _ := p.claims["events"].(map[string]any)
	ev, ok := events["https://schemas.openid.net/secevent/caep/event-type/session-revoked"].(map[string]any)
	if len(events) != 1 || !ok {
		t.Fatalf("events %v", events)
	}
	reason, _ := ev["reason_admin"].(map[string]any)
	if ev["initiating_entity"] != "admin" || ev["event_timestamp"] != float64(at.Unix()) || reason["en"] != "admin" {
		t.Fatalf("session-revoked %v", ev)
	}
}

func TestEachAccountEventMapsToItsCAEPOrRISCType(t *testing.T) {
	cases := []struct {
		e    identity.Event
		uri  string
		want map[string]any
	}{
		{identity.Event{Type: identity.EventCredentialChanged, User: "u", Actor: kernel.Principal{ID: "u"}, Data: map[string]any{"credential": "password"}},
			events.SETCredentialChange, map[string]any{"credential_type": "password", "change_type": "update", "initiating_entity": "user"}},
		{identity.Event{Type: identity.EventCredentialChanged, User: "u", Data: map[string]any{"credential": "passkey", "change": "create", "attachment": "platform"}},
			events.SETCredentialChange, map[string]any{"credential_type": "fido2-platform", "change_type": "create", "initiating_entity": "system"}},
		{identity.Event{Type: identity.EventSignInSucceeded, User: "u", Actor: kernel.Principal{ID: "u"}, Data: map[string]any{"amr": []string{"pwd", "otp"}}},
			events.SETSessionEstablished, map[string]any{"initiating_entity": "user"}},
		{identity.Event{Type: identity.EventUserDisabled, User: "u"}, events.SETAccountDisabled, map[string]any{}},
		{identity.Event{Type: identity.EventUserEnabled, User: "u"}, events.SETAccountEnabled, map[string]any{}},
		{identity.Event{Type: identity.EventUserDeleted, User: "u"}, events.SETAccountPurged, map[string]any{}},
	}
	for _, c := range cases {
		uri, claims, ok := events.SETEvent(c.e)
		if !ok || uri != c.uri {
			t.Fatalf("%s mapped to %q", c.e.Type, uri)
		}
		for k, v := range c.want {
			if claims[k] != v {
				t.Fatalf("%s: %s = %v, want %v", c.e.Type, k, claims[k], v)
			}
		}
	}
	for _, e := range []identity.Event{
		{Type: identity.EventSignInFailed, User: "u"},
		{Type: identity.EventUserUpdated, User: "u"},
		{Type: identity.EventSessionRevoked},
		{Type: identity.EventCredentialChanged, User: "u", Data: map[string]any{"credential": "carrier-pigeon"}},
	} {
		if uri, _, ok := events.SETEvent(e); ok {
			t.Fatalf("%s became %s", e.Type, uri)
		}
	}
}

func TestAnEventWithoutACAEPOrRISCTypeIsNotPushed(t *testing.T) {
	signer, key := setSigner(t)
	url, got := setReceiver(t, key)
	s := &events.SETSender{URL: url, Signer: signer}
	if err := s.Send(context.Background(), identity.Event{Type: identity.EventSignInFailed, User: "u"}); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		t.Fatalf("pushed %v", p.claims)
	default:
	}
}

func TestASETKeyPicksItsAlgorithmFromItsType(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	sec1, _ := x509.MarshalECPrivateKey(ec)
	strong, _ := rsa.GenerateKey(rand.Reader, 2048)
	weak, _ := rsa.GenerateKey(rand.Reader, 1024)
	for name, c := range map[string]struct {
		block *pem.Block
		alg   string
	}{
		"EC P-256 in SEC 1":   {&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1}, "ES256"},
		"RSA 2048 in PKCS #1": {&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(strong)}, "RS256"},
		"RSA 1024":            {&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(weak)}, ""},
		"a certificate":       {&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			method, key, err := events.ParseSETKey(pem.EncodeToMemory(c.block))
			if c.alg == "" {
				if err == nil {
					t.Fatalf("accepted as %v", method)
				}
				return
			}
			if err != nil || method.Alg() != c.alg || key == nil {
				t.Fatalf("= %v %v, want %s", method, err, c.alg)
			}
		})
	}
	if _, _, err := events.ParseSETKey([]byte("not pem")); err == nil {
		t.Fatal("accepted a file that is not PEM")
	}
}
