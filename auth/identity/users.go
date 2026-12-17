package identity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// Kind says whether a User is a person or a service account.
type Kind string

const (
	Person  Kind = "person"
	Service Kind = "service"
)

// User is one account. Source is where it was first made ("local", "oidc:<issuer>", "proxy",
// "htpasswd"); Stamp changes on every credential or role change. Attributes never decide access.
// Locale is a BCP 47 tag and ZoneInfo an IANA zone, as OIDC Core 5.1 names them.
type User struct {
	ID, Login, Name, Email string
	EmailVerified          bool
	Locale, ZoneInfo       string
	Kind                   Kind
	Disabled               bool
	MustChange             bool
	Source                 string
	Stamp                  string
	Attributes             map[string]any
	Created, Updated       time.Time
	// LastSignIn is zero until the first sign-in; only SetLastSignIn moves it, never Update.
	LastSignIn time.Time
	// ExpiresAt, when set, is when the account stops signing in.
	ExpiresAt *time.Time
	// MustChangeSince is when a temporary password was set with MustChange; it expires a set time
	// after. Zero with MustChange is the user's own password, which does not expire.
	MustChangeSince time.Time
	// ClaimRoles are the roles the groups of the last sign-in mapped to; nil is never recorded.
	// Only a ClaimRoleRecorder moves it, never Update.
	ClaimRoles []string
	// ShortPassword is a password set under the minimum that holds only with a second factor.
	ShortPassword bool
	// Owner is the user who created a service account; "" for a person or an unknown creator.
	Owner string
	// Pending is an account an identity provider made in approval mode, waiting for an
	// administrator to enable it; enabling it through web.Accounts clears it.
	Pending bool
}

// Expired reports whether u has an ExpiresAt at or before now.
func (u User) Expired(now time.Time) bool { return u.ExpiresAt != nil && !now.Before(*u.ExpiresAt) }

// Idle is when u last signed in, or when it was created if it never did.
func (u User) Idle() time.Time {
	if u.LastSignIn.IsZero() {
		return u.Created
	}
	return u.LastSignIn
}

const oidcSource = "oidc:"

// IdPStale reports whether u comes from an OpenID Provider and last signed in more than maxAge
// before now, so its groups claim may be out of date; maxAge 0 is never.
func (u User) IdPStale(now time.Time, maxAge time.Duration) bool {
	return maxAge > 0 && strings.HasPrefix(u.Source, oidcSource) && now.Sub(u.Idle()) > maxAge
}

// UserQuery picks a page of users sorted by login. Prefix matches the start of login or email,
// case-sensitively; Disabled, when set, keeps only users in that state. Cursor is a previous
// List's next cursor; Limit 0 is 50 and is capped at 500.
type UserQuery struct {
	Prefix   string
	Disabled *bool
	Cursor   string
	Limit    int
}

const defaultListLimit = 50

// MaxListLimit is the largest page a list returns, whatever Limit asks for.
const MaxListLimit = 500

// PageLimit is q.Limit with its default and cap applied.
func (q UserQuery) PageLimit() int {
	switch {
	case q.Limit <= 0:
		return defaultListLimit
	case q.Limit > MaxListLimit:
		return MaxListLimit
	}
	return q.Limit
}

// After is the login q.Cursor stands for, "" for the first page, or ErrBadCursor.
func (q UserQuery) After() (string, error) {
	if q.Cursor == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
	if err != nil || len(b) == 0 || !isText(b) {
		return "", ErrBadCursor
	}
	return string(b), nil
}

func isText(b []byte) bool { return utf8.Valid(b) && !strings.ContainsRune(string(b), 0) }

// CursorAfter is the cursor of the page that starts after login.
func CursorAfter(login string) string { return base64.RawURLEncoding.EncodeToString([]byte(login)) }

var (
	// ErrNoUser is what a UserStore returns for an id, login or source it does not hold.
	ErrNoUser = errors.New("identity: no such user")
	// ErrLoginTaken is a Create or Update whose login another user already has.
	ErrLoginTaken = errors.New("identity: the login is taken")
	// ErrSourceTaken is a Link of a source subject that is linked to another user.
	ErrSourceTaken = errors.New("identity: the sign-in source is linked to another user")
	// ErrNoPassword is a user without a local password.
	ErrNoPassword = errors.New("identity: the user has no password")
	// ErrBadCursor is a UserQuery.Cursor that no List returned.
	ErrBadCursor = errors.New("identity: the list cursor is not valid")
	// ErrNoInvite is an invite that is unknown, used, or expired.
	ErrNoInvite = errors.New("identity: the invite is unknown, used or expired")
	// ErrNoReset is a password reset token that is unknown, used, or expired.
	ErrNoReset = errors.New("identity: the password reset link is unknown, used or expired")
)

// UserStore keeps users. List gives one page and the next cursor, "" on the last. Link ties one
// (source, subject) to a user; Unlink of an unknown pair is nil. Update replaces the whole row,
// so change a user through Edit; Delete also removes its links and password.
type UserStore interface {
	UserEditor

	Create(ctx context.Context, u User) error
	Get(ctx context.Context, id string) (User, error)
	ByLogin(ctx context.Context, login string) (User, error)
	BySource(ctx context.Context, source, subject string) (User, error)
	Link(ctx context.Context, userID, source, subject string) error
	Unlink(ctx context.Context, source, subject string) error
	Update(ctx context.Context, u User) error
	List(ctx context.Context, q UserQuery) ([]User, string, error)
	Delete(ctx context.Context, id string) error
	Count(ctx context.Context) (int, error)
}

// UserEditor changes a user as it is now. Edit locks user id, hands change the current row and
// stores what change leaves in one step, so no concurrent change is undone; an error from change
// stores nothing. change only sets fields: it must not call the store.
type UserEditor interface {
	Edit(ctx context.Context, id string, change func(*User) error) (User, error)
}

// PasswordRehasher is a CredentialStore that replaces a stored hash only while it is still old,
// so re-hashing at sign-in never undoes a password changed meanwhile; it reports whether it did.
type PasswordRehasher interface {
	RehashPassword(ctx context.Context, userID, old, phc string) (bool, error)
}

// SourceLister is a UserStore that lists the sign-in sources linked to a user, such as
// "oidc:<issuer>" or "proxy", sorted; a user with none, or no such user, has an empty list.
type SourceLister interface {
	Sources(ctx context.Context, userID string) ([]string, error)
}

// ClaimRoleRecorder is a UserStore that keeps the roles a user's last sign-in mapped to, as
// User.ClaimRoles reads them; roles is stored as given, nil as never recorded.
type ClaimRoleRecorder interface {
	SetClaimRoles(ctx context.Context, userID string, roles []string) error
}

// Throttle is the failure count of one key since First, the last at Last.
type Throttle struct {
	Fails       int
	First, Last time.Time
}

// CredentialStore keeps password hashes and sign-in failure counts. Password of a user without
// one is ErrNoPassword; Throttle of an unknown key is the zero Throttle.
type CredentialStore interface {
	Password(ctx context.Context, userID string) (string, error)
	SetPassword(ctx context.Context, userID, phc string) error
	Throttle(ctx context.Context, key string) (Throttle, error)
	Fail(ctx context.Context, key string, at time.Time) error
	Clear(ctx context.Context, key string) error
}

// Invite lets whoever holds its token create the account Login with Roles before Expires.
// TokenHash is the SHA-256 of the token; Used is when it was consumed, zero until then.
type Invite struct {
	TokenHash [32]byte
	Login     string
	Roles     []string
	Expires   time.Time
	Used      time.Time
}

// InviteStore keeps invites. ConsumeInvite marks one used at now and returns it, once; else
// ErrNoInvite. Invites lists the unused ones valid at now, soonest to expire first; SweepInvites
// drops used and expired ones, DropInvite one invite or ErrNoInvite.
type InviteStore interface {
	PutInvite(ctx context.Context, inv Invite) error
	ConsumeInvite(ctx context.Context, tokenHash [32]byte, now time.Time) (Invite, error)
	SweepInvites(ctx context.Context, now time.Time) (int, error)
	Invites(ctx context.Context, now time.Time) ([]Invite, error)
	DropInvite(ctx context.Context, tokenHash [32]byte) error
}

// PasswordReset lets whoever holds its token set a new password for UserID before Expires.
// TokenHash is the SHA-256 of the token; Used is when it was consumed, zero until then.
type PasswordReset struct {
	TokenHash [32]byte
	UserID    string
	Expires   time.Time
	Used      time.Time
}

// ResetStore keeps password reset tokens. ConsumeReset marks one used at now and returns it,
// once: a second call, or one at or after Expires, is ErrNoReset. DropResets removes every
// token of a user; SweepResets drops used and expired ones.
type ResetStore interface {
	PutReset(ctx context.Context, r PasswordReset) error
	ConsumeReset(ctx context.Context, tokenHash [32]byte, now time.Time) (PasswordReset, error)
	DropResets(ctx context.Context, userID string) error
	SweepResets(ctx context.Context, now time.Time) (int, error)
}

// SignInRecorder moves a user's LastSignIn; an unknown user is ErrNoUser.
type SignInRecorder interface {
	SetLastSignIn(ctx context.Context, userID string, at time.Time) error
}

// Tombstone is a sign-in source subject whose user was deleted. A sign-in through that source
// never makes a new account for it until an administrator lifts the tombstone.
type Tombstone struct {
	Source, Subject string
	UserID, Login   string
	Deleted         time.Time
}

// ErrNoTombstone is a source subject a TombstoneStore holds no tombstone for.
var ErrNoTombstone = errors.New("identity: no such blocked sign-in")

// TombstoneStore keeps tombstones: an AccountStore's Delete leaves one for each link of the deleted
// user. Tombstones lists them by source then subject; LiftTombstone of an unknown pair is
// ErrNoTombstone.
type TombstoneStore interface {
	Tombstone(ctx context.Context, source, subject string) (Tombstone, error)
	Tombstones(ctx context.Context) ([]Tombstone, error)
	LiftTombstone(ctx context.Context, source, subject string) error
}

// AccountStore is the UserStore, CredentialStore, InviteStore, ResetStore, SignInRecorder and
// TombstoneStore one database keeps together.
type AccountStore interface {
	UserStore
	CredentialStore
	InviteStore
	ResetStore
	SignInRecorder
	TombstoneStore
}

// NewID is a random user id.
func NewID() string { return random(16) }

// NewStamp is a random stamp, to set on a User whenever its credentials or roles change.
func NewStamp() string { return random(16) }

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
