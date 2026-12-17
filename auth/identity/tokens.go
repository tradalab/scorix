package identity

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/pat"
)

// Token is one access token of a user, kept by the SHA-256 of its text. Abilities are the
// permissions it may use, "*" for all its owner has; zero Expires means it does not expire.
type Token struct {
	Hash      [32]byte
	UserID    string
	Name      string
	Abilities []string
	Expires   time.Time
	LastUsed  time.Time
	Created   time.Time
}

// ErrNoToken is a token hash a TokenStore does not hold.
var ErrNoToken = errors.New("identity: no such token")

// TokenStore keeps access tokens. Tokens lists a user's by creation time; DeleteToken of an
// unknown hash is ErrNoToken; Touch of an unknown hash is nil.
type TokenStore interface {
	PutToken(ctx context.Context, t Token) error
	Token(ctx context.Context, hash [32]byte) (Token, error)
	Tokens(ctx context.Context, userID string) ([]Token, error)
	Touch(ctx context.Context, hash [32]byte, at time.Time) error
	DeleteToken(ctx context.Context, hash [32]byte) error
	DeleteTokens(ctx context.Context, userID string) (int, error)
}

// PATs is a pat.Store over Tokens and Users: a token works while its owner exists, is enabled and
// is not IdPStale for IdPMaxAge, whatever the stamp. Permissions, when set, is what the owner may
// do now, and cuts a token's abilities down to its scopes.
type PATs struct {
	Tokens      TokenStore
	Users       UserStore
	Permissions func(ctx context.Context, owner User) ([]string, error)
	Now         func() time.Time
	IdPMaxAge   time.Duration
}

var _ pat.Store = (*PATs)(nil)

func (p *PATs) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Issue makes a token with prefix for owner userID and stores its hash; the token text is
// returned once. An unknown or disabled owner is ErrNoUser.
func (p *PATs) Issue(ctx context.Context, prefix, userID, name string, abilities []string, expires time.Time) (string, Token, error) {
	u, err := p.Users.Get(ctx, userID)
	if err != nil {
		return "", Token{}, err
	}
	if u.Disabled || u.Expired(p.now()) {
		return "", Token{}, ErrNoUser
	}
	text, hash, err := pat.New(prefix)
	if err != nil {
		return "", Token{}, err
	}
	t := Token{Hash: hash, UserID: userID, Name: name, Abilities: slices.Clone(abilities), Expires: expires, Created: p.now()}
	if err := p.Tokens.PutToken(ctx, t); err != nil {
		return "", Token{}, err
	}
	return text, t, nil
}

func (p *PATs) Lookup(ctx context.Context, hash [32]byte) (pat.Grant, error) {
	t, err := p.Tokens.Token(ctx, hash)
	if errors.Is(err, ErrNoToken) {
		return pat.Grant{}, pat.ErrUnknown
	}
	if err != nil {
		return pat.Grant{}, err
	}
	u, err := p.Users.Get(ctx, t.UserID)
	if errors.Is(err, ErrNoUser) {
		return pat.Grant{}, pat.ErrUnknown
	}
	if err != nil {
		return pat.Grant{}, err
	}
	if now := p.now(); u.Disabled || u.Expired(now) || u.IdPStale(now, p.IdPMaxAge) {
		return pat.Grant{}, pat.ErrUnknown
	}
	scopes := slices.Clone(t.Abilities)
	if p.Permissions != nil {
		held, err := p.Permissions(ctx, u)
		if err != nil {
			return pat.Grant{}, err
		}
		scopes = Intersect(scopes, held)
	}
	kind := kernel.User
	if u.Kind == Service {
		kind = kernel.Service
	}
	return pat.Grant{Principal: kernel.Principal{Kind: kind, ID: u.ID}, Scopes: scopes, Expires: t.Expires}, nil
}

func (p *PATs) Used(ctx context.Context, hash [32]byte, at time.Time) {
	if err := p.Tokens.Touch(ctx, hash, at); err != nil {
		observe.Log(ctx).Warn("identity: record token use", "err", err)
	}
}

// Intersect is the permissions in both abilities and held, where "*" in either stands for all
// of the other. The result is sorted and has no duplicates.
func Intersect(abilities, held []string) []string {
	var out []string
	switch {
	case slices.Contains(abilities, "*"):
		out = slices.Clone(held)
	case slices.Contains(held, "*"):
		out = slices.Clone(abilities)
	default:
		for _, a := range abilities {
			if slices.Contains(held, a) {
				out = append(out, a)
			}
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if out == nil {
		out = []string{}
	}
	return out
}

// NewServiceAccount creates a service account: a User of Kind Service with no password, which
// signs in only with tokens.
func NewServiceAccount(ctx context.Context, users UserStore, login, name string, now time.Time) (User, error) {
	u := User{ID: NewID(), Login: login, Name: name, Kind: Service, Source: "local", Stamp: NewStamp(), Created: now, Updated: now}
	if err := users.Create(ctx, u); err != nil {
		return User{}, err
	}
	return u, nil
}
