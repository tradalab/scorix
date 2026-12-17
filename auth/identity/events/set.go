package events

import (
	"github.com/tradalab/scorix/auth/identity"

	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/observe"
)

const (
	caepEventType = "https://schemas.openid.net/secevent/caep/event-type/"
	riscEventType = "https://schemas.openid.net/secevent/risc/event-type/"

	SETSessionRevoked     = caepEventType + "session-revoked"
	SETCredentialChange   = caepEventType + "credential-change"
	SETSessionEstablished = caepEventType + "session-established"
	SETAccountDisabled    = riscEventType + "account-disabled"
	SETAccountEnabled     = riscEventType + "account-enabled"
	SETAccountPurged      = riscEventType + "account-purged"
)

// SETMediaType is the Content-Type of a pushed Security Event Token (RFC 8417, RFC 8935).
const SETMediaType = "application/secevent+jwt"

// SETSigner signs Security Event Tokens: Issuer is iss, Audience is aud, Key signs with Method
// and KeyID, when set, is the kid header.
type SETSigner struct {
	Issuer   string
	Audience []string
	Method   jwt.SigningMethod
	Key      any
	KeyID    string
}

var credentialTypes = map[string]string{"password": "password", "mfa": "app", "passkey": "fido2-roaming"}

const (
	credentialFIDO2Platform = "fido2-platform"
	credentialFIDO2Roaming  = "fido2-roaming"
)

var roamingTransports = map[string]bool{"usb": true, "nfc": true, "ble": true, "smart-card": true, "hybrid": true}

func passkeyCredentialType(attachment string, transports []string) string {
	switch attachment {
	case identity.AttachmentPlatform:
		return credentialFIDO2Platform
	case identity.AttachmentCrossPlatform:
		return credentialFIDO2Roaming
	}
	internal := false
	for _, t := range transports {
		if roamingTransports[t] {
			return credentialFIDO2Roaming
		}
		internal = internal || t == "internal"
	}
	if internal {
		return credentialFIDO2Platform
	}
	return credentialFIDO2Roaming
}

var changeTypes = map[string]bool{"create": true, "revoke": true, "update": true, "delete": true}

// SETEvent maps e to a CAEP or RISC event type and its claims; ok is false for an event with no
// mapping or no user.
func SETEvent(e identity.Event) (uri string, claims map[string]any, ok bool) {
	if e.User == "" {
		return "", nil, false
	}
	claims = map[string]any{}
	switch e.Type {
	case identity.EventSessionRevoked:
		uri = SETSessionRevoked
	case identity.EventCredentialChanged:
		credential := str(e.Data["credential"])
		kind, known := credentialTypes[credential]
		if !known {
			return "", nil, false
		}
		if credential == "passkey" {
			kind = passkeyCredentialType(str(e.Data["attachment"]), strs(e.Data["transports"]))
		}
		change := str(e.Data["change"])
		if !changeTypes[change] {
			change = "update"
		}
		uri, claims["credential_type"], claims["change_type"] = SETCredentialChange, kind, change
	case identity.EventSignInSucceeded:
		uri = SETSessionEstablished
		if amr := strs(e.Data["amr"]); len(amr) > 0 {
			claims["amr"] = amr
		}
	case identity.EventUserDisabled:
		uri = SETAccountDisabled
	case identity.EventUserEnabled:
		uri = SETAccountEnabled
	case identity.EventUserDeleted:
		uri = SETAccountPurged
	default:
		return "", nil, false
	}
	if !e.At.IsZero() {
		claims["event_timestamp"] = e.At.Unix()
	}
	if uri != SETAccountDisabled && uri != SETAccountEnabled && uri != SETAccountPurged {
		claims["initiating_entity"] = initiator(e)
		if reason := str(e.Data["reason"]); reason != "" {
			claims["reason_admin"] = map[string]string{"en": reason}
		}
	}
	return uri, claims, true
}

func initiator(e identity.Event) string {
	switch e.Actor.ID {
	case "":
		return "system"
	case e.User:
		return "user"
	default:
		return "admin"
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func strs(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, it := range x {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (s SETSigner) subject(e identity.Event) map[string]any {
	user := map[string]any{"format": "iss_sub", "iss": s.Issuer, "sub": e.User}
	if e.Type != identity.EventSessionRevoked {
		return user
	}
	session := str(e.Data["session"])
	if session == "" {
		return user
	}
	return map[string]any{"format": "complex", "user": user, "session": map[string]any{"format": "opaque", "id": session}}
}

// Sign returns e as a signed SET issued at now, or "" when SETEvent has no mapping for e.
func (s SETSigner) Sign(e identity.Event, now time.Time) (string, error) {
	uri, claims, ok := SETEvent(e)
	if !ok {
		return "", nil
	}
	if s.Method == nil || s.Key == nil {
		return "", errors.New("identity: a SET signer needs a Method and a Key")
	}
	jti := identity.NewDeliveryID()
	body := jwt.MapClaims{
		"iss":    s.Issuer,
		"iat":    now.Unix(),
		"jti":    jti,
		"txn":    jti,
		"sub_id": s.subject(e),
		"events": map[string]any{uri: claims},
	}
	switch len(s.Audience) {
	case 0:
	case 1:
		body["aud"] = s.Audience[0]
	default:
		body["aud"] = s.Audience
	}
	tok := jwt.NewWithClaims(s.Method, body)
	tok.Header["typ"] = "secevent+jwt"
	if s.KeyID != "" {
		tok.Header["kid"] = s.KeyID
	}
	return tok.SignedString(s.Key)
}

// SETSender pushes events to URL as SETs (RFC 8935), retrying like WebhookSender; an event
// SETEvent does not map is not sent.
type SETSender struct {
	URL      string
	Signer   SETSigner
	Client   *http.Client
	Attempts int
	Backoff  time.Duration
	Now      func() time.Time
}

// Send delivers e and returns the last failure.
func (s *SETSender) Send(ctx context.Context, e identity.Event) error {
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	token, err := s.Signer.Sign(e, now)
	if err != nil || token == "" {
		return err
	}
	return retried(ctx, s.Attempts, s.Backoff, func() (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader([]byte(token)))
		if err != nil {
			return false, fmt.Errorf("identity: set: %w", err)
		}
		req.Header.Set("Content-Type", SETMediaType)
		req.Header.Set("Accept", "application/json")
		return pushed(ctx, s.Client, req, "set")
	})
}

// SETSink is a Hooks.Durable sink pushing each mapped event to url as a SET signed by signer,
// once per call; the Dispatcher retries.
func SETSink(url string, signer SETSigner) func(ctx context.Context, e identity.Event) error {
	s := &SETSender{URL: url, Signer: signer, Client: &http.Client{Timeout: 10 * time.Second}, Attempts: 1}
	return s.Send
}

// SETEvents is an Events sink that pushes each mapped event to url as a SET signed by signer;
// failures are logged. Put it behind an EventQueue so a slow receiver blocks no one.
func SETEvents(url string, signer SETSigner) func(ctx context.Context, e identity.Event) {
	s := &SETSender{URL: url, Signer: signer, Client: &http.Client{Timeout: 10 * time.Second}}
	return func(ctx context.Context, e identity.Event) {
		if err := s.Send(ctx, e); err != nil {
			observe.Log(ctx).Warn("identity: deliver security event", "type", e.Type, "err", err)
		}
	}
}

// ParseSETKey reads a PEM private key for a SETSigner: EC P-256 signs with ES256 and RSA of at
// least 2048 bits with RS256. Any other key, or no PEM block, is an error.
func ParseSETKey(pemBytes []byte) (jwt.SigningMethod, crypto.Signer, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, nil, errors.New("identity: the SET key is not PEM")
	}
	var (
		key any
		err error
	)
	switch block.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	default:
		return nil, nil, fmt.Errorf("identity: the SET key is a PEM %q block; want a private key", block.Type)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("identity: the SET key: %w", err)
	}
	switch k := key.(type) {
	case *ecdsa.PrivateKey:
		if k.Curve != elliptic.P256() {
			return nil, nil, fmt.Errorf("identity: the SET key is EC %s; want P-256", k.Curve.Params().Name)
		}
		return jwt.SigningMethodES256, k, nil
	case *rsa.PrivateKey:
		if k.N.BitLen() < 2048 {
			return nil, nil, fmt.Errorf("identity: the SET key is RSA of %d bits; want 2048 or more", k.N.BitLen())
		}
		return jwt.SigningMethodRS256, k, nil
	}
	return nil, nil, fmt.Errorf("identity: the SET key is a %T; want EC P-256 or RSA", key)
}
