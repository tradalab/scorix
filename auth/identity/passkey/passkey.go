// Package passkey runs WebAuthn ceremonies for identity.WebAuthn on github.com/go-webauthn/webauthn:
// discoverable passkeys with user verification for a sign-in without a password, and any passkey
// of the user as a second factor.
package passkey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/tradalab/scorix/auth/identity"
)

// Config names the relying party. Origins are the exact origins pages are served from, such as
// "https://app.example.com"; RPID is a registrable suffix of their host, their host when empty.
type Config struct {
	RPID    string
	Name    string
	Origins []string
}

// RP is an identity.WebAuthn for one relying party.
type RP struct {
	wa *webauthn.WebAuthn
}

var _ identity.WebAuthn = (*RP)(nil)

// New checks c and builds the RP; it is an error naming the field when one is missing or malformed.
func New(c Config) (*RP, error) {
	if len(c.Origins) == 0 {
		return nil, errors.New("passkey: no origin; passkeys need the exact origin the sign-in pages are served from")
	}
	for _, o := range c.Origins {
		u, err := url.Parse(o)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Path != "" || u.RawQuery != "" {
			return nil, fmt.Errorf("passkey: origin %q is not scheme://host[:port]", o)
		}
	}
	if c.RPID == "" {
		u, _ := url.Parse(c.Origins[0])
		c.RPID = u.Hostname()
	}
	if c.Name == "" {
		c.Name = c.RPID
	}
	for _, o := range c.Origins {
		u, _ := url.Parse(o)
		if h := u.Hostname(); h != c.RPID && !strings.HasSuffix(h, "."+c.RPID) {
			return nil, fmt.Errorf("passkey: origin %q is not on the relying party id %q or a subdomain of it", o, c.RPID)
		}
	}
	wa, err := webauthn.New(&webauthn.Config{
		RPID:                  c.RPID,
		RPDisplayName:         c.Name,
		RPOrigins:             c.Origins,
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("passkey: %w", err)
	}
	return &RP{wa: wa}, nil
}

type user struct {
	u    identity.User
	have []identity.Passkey
}

func (x user) WebAuthnID() []byte { return []byte(x.u.ID) }

func (x user) WebAuthnName() string { return x.u.Login }

func (x user) WebAuthnDisplayName() string {
	if x.u.Name != "" {
		return x.u.Name
	}
	return x.u.Login
}

func (x user) WebAuthnCredentials() []webauthn.Credential {
	out := make([]webauthn.Credential, 0, len(x.have))
	for _, p := range x.have {
		ts := make([]protocol.AuthenticatorTransport, 0, len(p.Transports))
		for _, t := range p.Transports {
			ts = append(ts, protocol.AuthenticatorTransport(t))
		}
		out = append(out, webauthn.Credential{
			ID:              p.CredentialID,
			PublicKey:       p.PublicKey,
			AttestationType: "none",
			Transport:       ts,
			Flags:           webauthn.CredentialFlags{UserPresent: true, BackupEligible: p.BackupEligible, BackupState: p.BackupState},
			Authenticator:   webauthn.Authenticator{AAGUID: p.AAGUID, SignCount: p.SignCount},
		})
	}
	return out
}

// BeginRegistration asks the browser for a new discoverable passkey that verifies the user and
// is none of have.
func (rp *RP) BeginRegistration(u identity.User, have []identity.Passkey) ([]byte, []byte, error) {
	x := user{u: u, have: have}
	creation, session, err := rp.wa.BeginRegistration(x, webauthn.WithExclusions(webauthn.Credentials(x.WebAuthnCredentials()).CredentialDescriptors()))
	if err != nil {
		return nil, nil, fmt.Errorf("passkey: begin registration: %w", err)
	}
	return encode(creation, session)
}

// FinishRegistration checks response against state and returns the new passkey of u, unlabelled
// and not yet stored; a response that does not verify is identity.ErrPasskeyRefused.
func (rp *RP) FinishRegistration(u identity.User, state, response []byte) (identity.Passkey, error) {
	var session webauthn.SessionData
	if err := json.Unmarshal(state, &session); err != nil {
		return identity.Passkey{}, fmt.Errorf("passkey: registration state: %w", err)
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(response)
	if err != nil {
		return identity.Passkey{}, refused(err)
	}
	c, err := rp.wa.CreateCredential(user{u: u}, session, parsed)
	if err != nil {
		return identity.Passkey{}, refused(err)
	}
	p := identity.Passkey{
		UserID:         u.ID,
		CredentialID:   c.ID,
		PublicKey:      c.PublicKey,
		SignCount:      c.Authenticator.SignCount,
		Transports:     []string{},
		Attachment:     string(c.Authenticator.Attachment),
		BackupEligible: c.Flags.BackupEligible,
		BackupState:    c.Flags.BackupState,
	}
	if len(c.Authenticator.AAGUID) > 0 && !bytes.Equal(c.Authenticator.AAGUID, make([]byte, len(c.Authenticator.AAGUID))) {
		p.AAGUID = c.Authenticator.AAGUID
	}
	for _, t := range c.Transport {
		p.Transports = append(p.Transports, string(t))
	}
	return p, nil
}

// BeginLogin asks the browser for one of have, the passkeys of userID, as a second factor; with
// userID empty it asks for any discoverable passkey of this site and user verification.
func (rp *RP) BeginLogin(userID string, have []identity.Passkey) ([]byte, []byte, error) {
	if userID == "" {
		assertion, session, err := rp.wa.BeginDiscoverableLogin()
		if err != nil {
			return nil, nil, fmt.Errorf("passkey: begin login: %w", err)
		}
		return encode(assertion, session)
	}
	x := user{u: identity.User{ID: userID}, have: have}
	assertion, session, err := rp.wa.BeginLogin(x, webauthn.WithUserVerification(protocol.VerificationPreferred))
	if err != nil {
		return nil, nil, fmt.Errorf("passkey: begin login: %w", err)
	}
	return encode(assertion, session)
}

// BeginVerify asks the browser for one of have, the passkeys of userID, with user verification
// required, so a confirmation proves both the device and the person.
func (rp *RP) BeginVerify(userID string, have []identity.Passkey) ([]byte, []byte, error) {
	x := user{u: identity.User{ID: userID}, have: have}
	assertion, session, err := rp.wa.BeginLogin(x, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, nil, fmt.Errorf("passkey: begin verify: %w", err)
	}
	return encode(assertion, session)
}

// FinishLogin checks response against state with the passkeys owner returns, and reports the user,
// the passkey with its new sign count, user verification and a sign count that went back.
func (rp *RP) FinishLogin(ctx context.Context, state, response []byte, owner identity.PasskeyOwner) (identity.PasskeyAssertion, error) {
	var session webauthn.SessionData
	if err := json.Unmarshal(state, &session); err != nil {
		return identity.PasskeyAssertion{}, fmt.Errorf("passkey: login state: %w", err)
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(response)
	if err != nil {
		return identity.PasskeyAssertion{}, refused(err)
	}
	var (
		found     user
		lookupErr error
	)
	lookup := func(rawID, handle []byte) (webauthn.User, error) {
		u, have, err := owner(ctx, rawID, handle)
		if err != nil {
			lookupErr = err
			return nil, err
		}
		found = user{u: u, have: have}
		return found, nil
	}
	var c *webauthn.Credential
	if len(session.UserID) == 0 {
		_, c, err = rp.wa.ValidatePasskeyLogin(lookup, session, parsed)
	} else if _, err = lookup(parsed.RawID, nil); err == nil {
		if !bytes.Equal([]byte(found.u.ID), session.UserID) {
			return identity.PasskeyAssertion{}, refused(errors.New("the passkey belongs to another user"))
		}
		c, err = rp.wa.ValidateLogin(found, session, parsed)
	}
	if err != nil {
		if lookupErr != nil && !errors.Is(lookupErr, identity.ErrNoPasskey) && !errors.Is(lookupErr, identity.ErrNoUser) {
			return identity.PasskeyAssertion{}, lookupErr
		}
		return identity.PasskeyAssertion{}, refused(err)
	}
	var p identity.Passkey
	for _, h := range found.have {
		if bytes.Equal(h.CredentialID, c.ID) {
			p = h
		}
	}
	if p.CredentialID == nil {
		return identity.PasskeyAssertion{}, refused(errors.New("the passkey is not among the user's"))
	}
	flags := parsed.Response.AuthenticatorData.Flags
	p.SignCount, p.BackupState = parsed.Response.AuthenticatorData.Counter, flags.HasBackupState()
	return identity.PasskeyAssertion{
		User:         found.u,
		Passkey:      p,
		UserVerified: flags.UserVerified(),
		Cloned:       c.Authenticator.CloneWarning,
	}, nil
}

func refused(err error) error {
	return fmt.Errorf("%w: %w", identity.ErrPasskeyRefused, err)
}

func encode(options any, session *webauthn.SessionData) ([]byte, []byte, error) {
	o, err := json.Marshal(options)
	if err != nil {
		return nil, nil, err
	}
	s, err := json.Marshal(session)
	if err != nil {
		return nil, nil, err
	}
	return o, s, nil
}
