package identity

import (
	"context"
	"errors"
	"time"
)

// Passkey is one WebAuthn credential of a user. PublicKey is the COSE key; SignCount is the last
// counter the authenticator reported. BackupEligible marks a key that may sync between devices.
// Attachment is AttachmentPlatform, AttachmentCrossPlatform or empty when the client did not say.
type Passkey struct {
	UserID         string
	CredentialID   []byte
	PublicKey      []byte
	SignCount      uint32
	Transports     []string
	Attachment     string
	AAGUID         []byte
	BackupEligible bool
	BackupState    bool
	Label          string
	Created        time.Time
	LastUsed       time.Time
}

const (
	AttachmentPlatform      = "platform"
	AttachmentCrossPlatform = "cross-platform"
)

var (
	// ErrNoPasskey is a credential id no user holds.
	ErrNoPasskey = errors.New("identity: no such passkey")
	// ErrPasskeyTaken is a Put of a credential id already stored.
	ErrPasskeyTaken = errors.New("identity: the passkey is already registered")
	// ErrSignCountStale is a sign count at or below the stored one while either is not zero,
	// the sign of a cloned authenticator.
	ErrSignCountStale = errors.New("identity: the passkey sign count did not advance; the authenticator may be cloned")
	// ErrPasskeyRefused is a WebAuthn response that does not verify.
	ErrPasskeyRefused = errors.New("identity: the passkey was refused")
)

// PasskeyStore keeps passkeys. Put is ErrPasskeyTaken for a stored credential id; UpdateSignCount
// is one atomic write, ErrSignCountStale when the count does not advance. Delete, Rename, DeleteAll
// touch only userID's passkeys; Count reads how many each of userIDs holds at once, omitting zeros.
type PasskeyStore interface {
	Put(ctx context.Context, p Passkey) error
	List(ctx context.Context, userID string) ([]Passkey, error)
	ByCredentialID(ctx context.Context, credentialID []byte) (Passkey, error)
	UpdateSignCount(ctx context.Context, credentialID []byte, count uint32, backupState bool, at time.Time) error
	Rename(ctx context.Context, userID string, credentialID []byte, label string) error
	Delete(ctx context.Context, userID string, credentialID []byte) error
	DeleteAll(ctx context.Context, userID string) (int, error)
	Count(ctx context.Context, userIDs []string) (map[string]int, error)
}

// PasskeyAssertion is a verified passkey sign-in: the user and passkey it proved, the passkey's
// new sign count and backup state, whether the user was verified, and whether the count went back.
type PasskeyAssertion struct {
	User         User
	Passkey      Passkey
	UserVerified bool
	Cloned       bool
}

// PasskeyOwner finds the user holding credentialID and all their passkeys. userHandle is the
// user id the authenticator returned, empty when the ceremony named the user up front.
type PasskeyOwner func(ctx context.Context, credentialID, userHandle []byte) (User, []Passkey, error)

// WebAuthn runs passkey ceremonies; options go to the browser, state stays on the server. BeginLogin
// with an empty userID asks for any discoverable passkey of this site; BeginVerify asks for one of
// have with user verification required. FinishLogin answers both.
type WebAuthn interface {
	BeginRegistration(u User, have []Passkey) (options, state []byte, err error)
	FinishRegistration(u User, state, response []byte) (Passkey, error)
	BeginLogin(userID string, have []Passkey) (options, state []byte, err error)
	BeginVerify(userID string, have []Passkey) (options, state []byte, err error)
	FinishLogin(ctx context.Context, state, response []byte, owner PasskeyOwner) (PasskeyAssertion, error)
}

// Mailer sends a plain text email; the sign-in pages use it for magic links.
type Mailer interface {
	Send(ctx context.Context, to, subject, text string) error
}
