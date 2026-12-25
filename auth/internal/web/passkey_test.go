package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/passkey"
)

const (
	rpOrigin = "https://app.example"
	rpID     = "app.example"

	flagUP = 0x01
	flagUV = 0x04
	flagBE = 0x08
	flagBS = 0x10
	flagAT = 0x40
)

type authenticator struct {
	key     *ecdsa.PrivateKey
	id      []byte
	userID  string
	origin  string
	count   uint32
	synced  bool
	verify  bool
	created bool
	attach  string
	carry   []string
}

func newAuthenticator(t *testing.T) *authenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &authenticator{key: key, id: id, origin: rpOrigin, verify: true, carry: []string{"internal"}}
}

func cborHead(major byte, n uint64) []byte {
	m := major << 5
	switch {
	case n < 24:
		return []byte{m | byte(n)}
	case n < 1<<8:
		return []byte{m | 24, byte(n)}
	case n < 1<<16:
		return binary.BigEndian.AppendUint16([]byte{m | 25}, uint16(n))
	default:
		return binary.BigEndian.AppendUint32([]byte{m | 26}, uint32(n))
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
	out = append(append(out, cborInt(-3)...), cborBytes(y)...)
	return out
}

func (a *authenticator) flags() byte {
	f := byte(flagUP)
	if a.verify {
		f |= flagUV
	}
	if a.synced {
		f |= flagBE | flagBS
	}
	return f
}

func (a *authenticator) authData(extra byte, attested []byte) []byte {
	rp := sha256.Sum256([]byte(rpID))
	out := append(rp[:], a.flags()|extra)
	out = binary.BigEndian.AppendUint32(out, a.count)
	return append(out, attested...)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (a *authenticator) clientData(typ, challenge string) []byte {
	raw, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": a.origin, "crossOrigin": false})
	return raw
}

type creationOptions struct {
	PublicKey struct {
		Challenge string `json:"challenge"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
		AllowCredentials []struct {
			ID string `json:"id"`
		} `json:"allowCredentials"`
	} `json:"publicKey"`
}

func parseOptions(t *testing.T, raw string) creationOptions {
	t.Helper()
	var o creationOptions
	if err := json.Unmarshal([]byte(raw), &o); err != nil || o.PublicKey.Challenge == "" {
		t.Fatalf("options %q: %v", raw, err)
	}
	return o
}

func (a *authenticator) create(t *testing.T, options string) string {
	t.Helper()
	o := parseOptions(t, options)
	user, err := base64.RawURLEncoding.DecodeString(o.PublicKey.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.userID = string(user)
	attested := make([]byte, 16)
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(a.id)))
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
			"transports":        a.carry,
		},
	}
	if a.attach != "" {
		reply["authenticatorAttachment"] = a.attach
	}
	raw, _ := json.Marshal(reply)
	a.created = true
	return string(raw)
}

func (a *authenticator) get(t *testing.T, options string) string {
	t.Helper()
	o := parseOptions(t, options)
	data := a.authData(0, nil)
	client := a.clientData("webauthn.get", o.PublicKey.Challenge)
	sum := sha256.Sum256(append(append([]byte{}, data...), sha256Of(client)...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64(client),
			"authenticatorData": b64(data),
			"signature":         b64(sig),
			"userHandle":        b64([]byte(a.userID)),
		},
	})
	return string(raw)
}

func sha256Of(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

type eventLog struct {
	mu     sync.Mutex
	events []identity.Event
}

func (l *eventLog) add(_ context.Context, e identity.Event) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

func (l *eventLog) find(typ, reason string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		if e.Type == typ && (reason == "" || e.Data["reason"] == reason) {
			return true
		}
	}
	return false
}

func passkeySite(t *testing.T, o Options) (*site, identity.Stores, *eventLog) {
	t.Helper()
	events := &eventLog{}
	o.Hooks = &identity.Hooks{Events: events.add}
	s, st := storesSite(t, o)
	st.Passkeys = memory.NewPasskeys()
	s.srv.AttachStores(st, nil)
	rp, err := passkey.New(passkey.Config{RPID: rpID, Name: "Test", Origins: []string{rpOrigin}})
	if err != nil {
		t.Fatal(err)
	}
	s.srv.AttachPasskeys(rp)
	return s, st, events
}

func (s *site) register(t *testing.T, b *http.Client, a *authenticator) (int, string) {
	t.Helper()
	read(t)(b.Get(s.URL + "/auth" + registerPath))
	code, options := s.postHere(t, b, "/auth"+registerPath+"/begin", url.Values{})
	if code != 200 {
		return code, options
	}
	return s.postHere(t, b, "/auth"+registerPath+"/finish", url.Values{"response": {a.create(t, options)}, "label": {"laptop"}, "next": {"/keys"}})
}

func (s *site) usePasskey(t *testing.T, b *http.Client, a *authenticator, page string) (int, string) {
	t.Helper()
	read(t)(b.Get(s.URL + page))
	code, options := s.postHere(t, b, "/auth/passkey/begin", url.Values{})
	if code != 200 {
		return code, options
	}
	return s.postHere(t, b, "/auth/passkey/finish", url.Values{"response": {a.get(t, options)}, "next": {"/keys"}})
}

func storedPasskey(t *testing.T, st identity.Stores, a *authenticator, userID string, count uint32) {
	t.Helper()
	a.userID, a.count, a.created = userID, count, true
	p := identity.Passkey{UserID: userID, CredentialID: a.id, PublicKey: a.coseKey(), SignCount: count, BackupEligible: a.synced, BackupState: a.synced, Created: time.Now()}
	if err := st.Passkeys.Put(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func TestAPasskeySignsInWithoutAPassword(t *testing.T) {
	s, st, _ := passkeySite(t, Options{MFAACR: "mfa"})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	key := newAuthenticator(t)
	key.synced = true
	setup := browserFor(t)
	s.signIn(t, setup, "ana", goodPassword, "/")
	if code, got := s.register(t, setup, key); code != 200 || got != `{"next":"/keys"}`+"\n" {
		t.Fatalf("registering a passkey: %d %q", code, got)
	}
	list, _ := st.Passkeys.List(context.Background(), ana.ID)
	if len(list) != 1 || list[0].Label != "laptop" || !list[0].BackupEligible {
		t.Fatalf("stored passkeys %+v, want one synced passkey labelled laptop", list)
	}
	key.count = 1
	b := browserFor(t)
	code, got := s.usePasskey(t, b, key, "/auth/login")
	if code != 200 || got != `{"next":"/keys"}`+"\n" {
		t.Fatalf("a passkey sign-in: %d %q", code, got)
	}
	sess, ok := s.session(t, b)
	if !ok || sess.Principal.ID != ana.ID || strings.Join(sess.Info.Amr, ",") != "swk,user" || sess.Info.Acr != "mfa" {
		t.Fatalf("the passkey session: %+v %+v %v", sess.Principal, sess.Info, ok)
	}
	if got, _ := st.Passkeys.ByCredentialID(context.Background(), key.id); got.SignCount != 1 || got.LastUsed.IsZero() {
		t.Fatalf("after the sign-in the passkey has count %d, last used %v", got.SignCount, got.LastUsed)
	}
	if err := s.srv.Accounts().Delete(context.Background(), ana.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := st.Passkeys.List(context.Background(), ana.ID); len(list) != 0 {
		t.Fatalf("a deleted user kept %d passkeys", len(list))
	}
}

func TestAPasskeyOfADisabledUserFailsLikeAnyOther(t *testing.T) {
	s, st, _ := passkeySite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	key := newAuthenticator(t)
	storedPasskey(t, st, key, ana.ID, 0)
	if _, err := s.srv.Accounts().Update(context.Background(), ana.ID, UserChange{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	b := browserFor(t)
	code, got := s.usePasskey(t, b, key, "/auth/login")
	if code != http.StatusUnauthorized || got != `{"error":"This passkey cannot sign you in."}`+"\n" {
		t.Fatalf("a disabled user's passkey: %d %q", code, got)
	}
	stranger := newAuthenticator(t)
	stranger.userID = ana.ID
	if code, again := s.usePasskey(t, browserFor(t), stranger, "/auth/login"); code != http.StatusUnauthorized || again != got {
		t.Fatalf("an unknown passkey: %d %q, want the same answer as %q", code, again, got)
	}
}

func TestAPasskeyFromAnotherOriginIsRefused(t *testing.T) {
	s, st, events := passkeySite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	key := newAuthenticator(t)
	storedPasskey(t, st, key, ana.ID, 0)
	key.origin = "https://app.example.evil"
	b := browserFor(t)
	if code, got := s.usePasskey(t, b, key, "/auth/login"); code != http.StatusUnauthorized || !strings.Contains(got, "cannot sign you in") {
		t.Fatalf("a passkey answer made for another origin: %d %q", code, got)
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a passkey from another origin opened a session")
	}
	if !events.find(identity.EventSignInFailed, "") {
		t.Fatal("no signin.failed event")
	}
	key.origin = rpOrigin
	if code, got := s.usePasskey(t, b, key, "/auth/login"); code != 200 {
		t.Fatalf("the same passkey from its own origin: %d %q", code, got)
	}
}

func TestAClonedPasskeyIsRefused(t *testing.T) {
	s, st, events := passkeySite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	key := newAuthenticator(t)
	storedPasskey(t, st, key, ana.ID, 5)
	key.count = 10
	if code, got := s.usePasskey(t, browserFor(t), key, "/auth/login"); code != 200 {
		t.Fatalf("the genuine passkey: %d %q", code, got)
	}
	clone := *key
	clone.count = 7
	b := browserFor(t)
	if code, got := s.usePasskey(t, b, &clone, "/auth/login"); code != http.StatusUnauthorized || !strings.Contains(got, "cannot sign you in") {
		t.Fatalf("a clone whose count went back: %d %q", code, got)
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("the clone opened a session")
	}
	if !events.find(identity.EventSignInFailed, "passkey_cloned") {
		t.Fatal("no signin.failed event with reason passkey_cloned")
	}
	if got, _ := st.Passkeys.ByCredentialID(context.Background(), key.id); got.SignCount != 10 {
		t.Fatalf("the clone moved the stored count to %d", got.SignCount)
	}
}

func TestAPasskeyCanBeTheSecondFactor(t *testing.T) {
	s, st, _ := passkeySite(t, Options{MFAACR: "mfa"})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	key := newAuthenticator(t)
	storedPasskey(t, st, key, ana.ID, 0)
	b := browserFor(t)
	code, page := s.signIn(t, b, "ana", goodPassword, "/keys")
	if code != 200 || !strings.Contains(page, `id="passkey"`) || !strings.Contains(page, "Use one of your passkeys") {
		t.Fatalf("the password alone did not ask for the passkey: %d %q", code, page)
	}
	if _, ok := s.session(t, b); ok {
		t.Fatal("a session began before the passkey")
	}
	other := browserFor(t)
	bo := s.user(t, identity.User{Login: "bo"}, goodPassword)
	boKey := newAuthenticator(t)
	storedPasskey(t, st, boKey, bo.ID, 0)
	s.signIn(t, other, "ana", goodPassword, "/keys")
	if code, got := s.usePasskey(t, other, boKey, "/auth/mfa/passkey"); code != http.StatusUnauthorized {
		t.Fatalf("another user's passkey as ana's second factor: %d %q", code, got)
	}
	code, got := s.usePasskey(t, b, key, "/auth/mfa/passkey")
	if code != 200 || got != `{"next":"/keys"}`+"\n" {
		t.Fatalf("the passkey as the second factor: %d %q", code, got)
	}
	sess, ok := s.session(t, b)
	if !ok || sess.Principal.ID != ana.ID || strings.Join(sess.Info.Amr, ",") != "pwd,hwk,user" || sess.Info.Acr != "mfa" {
		t.Fatalf("the session after the passkey: %+v %+v %v", sess.Principal, sess.Info, ok)
	}
}

func TestRegisteringAPasskeyNeedsARecentSignIn(t *testing.T) {
	s, st, _ := passkeySite(t, Options{})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	s.clock.add(6 * time.Minute)
	res, err := b.Get(s.URL + "/auth" + registerPath)
	if code, page := body(t, res, err); code != 200 || res.Request.URL.Path != "/auth/confirm" || !strings.Contains(page, "Confirm it is you") {
		t.Fatalf("the register page after 6 minutes: %d at %s", code, res.Request.URL)
	}
	if code, got := s.postHere(t, b, "/auth"+registerPath+"/begin", url.Values{}); code != http.StatusUnauthorized || !strings.Contains(got, "Confirm it is you again") {
		t.Fatalf("beginning a registration after 6 minutes: %d %q", code, got)
	}
	if _, err := s.srv.BeginPasskey(context.Background(), ana.ID, "nobody"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.srv.FinishPasskey(context.Background(), ana.ID, "another session", []byte("{}"), ""); err != ErrNoCeremony {
		t.Fatalf("finishing a registration begun by another session = %v, want ErrNoCeremony", err)
	}
	if code, _ := s.post(t, b, "/auth/confirm", url.Values{"password": {goodPassword}, "next": {"/auth" + registerPath}}); code != 200 {
		t.Fatalf("confirming the password: %d", code)
	}
	key := newAuthenticator(t)
	if code, got := s.register(t, b, key); code != 200 {
		t.Fatalf("registering after the confirmation: %d %q", code, got)
	}
	if list, _ := st.Passkeys.List(context.Background(), ana.ID); len(list) != 1 {
		t.Fatalf("ana has %d passkeys, want 1", len(list))
	}
	if code, got := s.postHere(t, b, "/auth"+registerPath+"/finish", url.Values{"response": {key.create(t, `{"publicKey":{"challenge":"AAAAAAAAAAAAAAAAAAAAAA","user":{"id":"YW5h"}}}`)}}); code != http.StatusBadRequest {
		t.Fatalf("answering the spent registration again: %d %q", code, got)
	}
}

func (l *eventLog) credentialTypes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, e := range l.events {
		if _, claims, ok := events.SETEvent(e); ok && e.Type == identity.EventCredentialChanged {
			out = append(out, claims["credential_type"].(string)+"/"+claims["change_type"].(string))
		}
	}
	return out
}

func TestARoamingPasskeyIsReportedAsFido2Roaming(t *testing.T) {
	for _, c := range []struct {
		name, attach string
		carry        []string
		want         string
	}{
		{"a security key", identity.AttachmentCrossPlatform, []string{"usb", "nfc"}, "fido2-roaming"},
		{"a phone across devices", identity.AttachmentCrossPlatform, []string{"hybrid"}, "fido2-roaming"},
		{"the laptop itself", identity.AttachmentPlatform, []string{"internal"}, "fido2-platform"},
		{"no attachment but only an internal transport", "", []string{"internal"}, "fido2-platform"},
		{"no attachment but a usb transport", "", []string{"usb"}, "fido2-roaming"},
		{"nothing said at all", "", []string{}, "fido2-roaming"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, st, events := passkeySite(t, Options{})
			ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
			key := newAuthenticator(t)
			key.attach, key.carry = c.attach, c.carry
			b := browserFor(t)
			s.signIn(t, b, "ana", goodPassword, "/")
			if code, got := s.register(t, b, key); code != 200 {
				t.Fatalf("registering: %d %q", code, got)
			}
			got, err := st.Passkeys.ByCredentialID(context.Background(), key.id)
			if err != nil || got.Attachment != c.attach || strings.Join(got.Transports, ",") != strings.Join(c.carry, ",") {
				t.Fatalf("stored %+v %v, want attachment %q and transports %v", got, err, c.attach, c.carry)
			}
			if _, err := s.srv.Accounts().PasskeysChanged(context.Background(), ana, "", PasskeyDeleted, got); err != nil {
				t.Fatal(err)
			}
			want := c.want + "/create," + c.want + "/delete"
			if types := strings.Join(events.credentialTypes(), ","); types != want {
				t.Fatalf("CAEP credential changes %q, want %q", types, want)
			}
		})
	}
}

func (s *site) confirmWithPasskey(t *testing.T, b *http.Client, a *authenticator) (int, string, string) {
	t.Helper()
	read(t)(b.Get(s.URL + "/auth/confirm?next=/keys"))
	code, options := s.postHere(t, b, "/auth"+confirmPasskeyPath+"/begin", url.Values{})
	if code != 200 {
		return code, options, ""
	}
	code, got := s.postHere(t, b, "/auth"+confirmPasskeyPath+"/finish", url.Values{"response": {a.get(t, options)}, "next": {"/keys"}})
	return code, got, options
}

func TestAPasskeyConfirmsAStepUp(t *testing.T) {
	s, st, events := passkeySite(t, Options{MFAACR: "mfa"})
	ana := s.user(t, identity.User{Login: "ana"}, goodPassword)
	b := browserFor(t)
	s.signIn(t, b, "ana", goodPassword, "/")
	key := newAuthenticator(t)
	storedPasskey(t, st, key, ana.ID, 0)
	s.clock.add(10 * time.Minute)
	before, _ := s.session(t, b)
	if before.Info.Acr != "" || strings.Join(before.Info.Amr, ",") != "pwd" {
		t.Fatalf("the password session already holds %+v", before.Info)
	}
	_, page := read(t)(b.Get(s.URL + "/auth/confirm?next=/keys"))
	if strings.Contains(page, `name="password"`) || !strings.Contains(page, `data-begin="/auth`+confirmPasskeyPath+`/begin"`) {
		t.Fatalf("the confirm page of a user with a passkey offers the password alone: %q", page)
	}
	lazy := *key
	lazy.verify = false
	if code, got, _ := s.confirmWithPasskey(t, b, &lazy); code != http.StatusUnauthorized || !strings.Contains(got, "cannot sign you in") {
		t.Fatalf("a passkey without user verification confirmed: %d %q", code, got)
	}
	bo := s.user(t, identity.User{Login: "bo"}, goodPassword)
	boKey := newAuthenticator(t)
	storedPasskey(t, st, boKey, bo.ID, 0)
	if code, got, _ := s.confirmWithPasskey(t, b, boKey); code != http.StatusUnauthorized {
		t.Fatalf("bo's passkey confirmed ana: %d %q", code, got)
	}
	if !events.find(identity.EventSignInFailed, "") {
		t.Fatal("a refused confirmation raised no signin.failed event")
	}
	key.count = 1
	code, got, options := s.confirmWithPasskey(t, b, key)
	if code != 200 || got != `{"next":"/keys"}`+"\n" {
		t.Fatalf("confirming with the passkey: %d %q", code, got)
	}
	if !strings.Contains(options, `"userVerification":"required"`) {
		t.Fatalf("the confirmation did not require user verification: %s", options)
	}
	sess, ok := s.session(t, b)
	if !ok || sess.ID == before.ID || !sess.Info.AuthTime.Equal(s.clock.at()) {
		t.Fatalf("the confirmation did not start a new session with a new sign-in time: %+v %v", sess.Info, ok)
	}
	if _, err := s.sessions.Store.Get(context.Background(), before.ID); !errors.Is(err, identity.ErrNoSession) {
		t.Fatalf("the session from before the passkey step-up is still kept: %v", err)
	}
	if strings.Join(sess.Info.Amr, ",") != "pwd,hwk,user" || sess.Info.Acr != "mfa" {
		t.Fatalf("after a passkey confirmation amr %v acr %q, want pwd,hwk,user and mfa", sess.Info.Amr, sess.Info.Acr)
	}
	if code, got, _ := s.confirmWithPasskey(t, browserFor(t), key); code != http.StatusUnauthorized || !strings.Contains(got, "sign in first") {
		t.Fatalf("a browser with no session confirmed: %d %q", code, got)
	}
}
