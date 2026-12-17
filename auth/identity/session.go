package identity

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

// Session is one signed-in browser. ID is the SHA-256 of the cookie secret, never the secret;
// Subject and SID are the OpenID Provider's sub and sid claims, each after its issuer and a space.
type Session struct {
	ID                     [32]byte
	Principal              kernel.Principal
	Info                   kernel.AuthInfo
	Groups                 []string
	Stamp                  string
	Subject, SID, IDToken  string
	IP, UserAgent          string
	Created, Seen, Expires time.Time
}

// Issuer is the OpenID Provider the session signed in at, read from Subject; "" for the app's
// own accounts.
func (s Session) Issuer() string {
	issuer, _, _ := strings.Cut(s.Subject, " ")
	return issuer
}

// Handle names the session to its owner without being the secret.
func (s Session) Handle() string { return hex.EncodeToString(s.ID[:8]) }

// ErrNoSession is what a SessionStore returns for an id it does not hold.
var ErrNoSession = errors.New("identity: no such session")

// SessionStore keeps sessions; every method is safe to call from many goroutines and processes.
// Sweep removes the sessions whose Expires is before now.
type SessionStore interface {
	Put(ctx context.Context, s Session) error
	Get(ctx context.Context, id [32]byte) (Session, error)
	Touch(ctx context.Context, id [32]byte, seen time.Time) error
	Delete(ctx context.Context, id [32]byte) error
	BySubject(ctx context.Context, p kernel.Principal) ([]Session, error)
	DeleteBySubject(ctx context.Context, p kernel.Principal) (int, error)
	DeleteByOIDCSubject(ctx context.Context, sub string) (int, error)
	DeleteByOIDCSession(ctx context.Context, sid string) (int, error)
	Sweep(ctx context.Context, now time.Time) (int, error)
}

// SIDlessDeleter is a SessionStore that ends only the sessions of an OpenID Provider subject that
// kept no sid. Without it, Sessions.EndOIDCSubjectWithoutSID ends every session of the subject.
type SIDlessDeleter interface {
	DeleteByOIDCSubjectWithoutSID(ctx context.Context, sub string) (int, error)
}

// SessionRestamper is a SessionStore that moves only the Stamp of a live session, so keeping a
// session through a credential change never brings back one revoked meanwhile; an unknown id is nil.
type SessionRestamper interface {
	Restamp(ctx context.Context, id [32]byte, stamp string) error
}

// EndNotifier is a SessionStore that can tell at once when a session ends. The channel closes
// when id is deleted, or is closed already when id is unknown; stop releases it.
type EndNotifier interface {
	Ended(id [32]byte) (ended <-chan struct{}, stop func())
}

// StampSource reports a principal's current stamp; a session signed in under another stamp ends.
type StampSource interface {
	Stamp(ctx context.Context, p kernel.Principal) (string, error)
}

// SecretOf reads the session secret a call carries, or "" when it carries none.
type SecretOf func(kernel.Call) string

// Sessions signs browsers in on a SessionStore: a session ends after Idle without a request, at
// Absolute after sign-in, on End, or when Stamps reports a new stamp. Zero fields take defaults.
type Sessions struct {
	Store          SessionStore
	Idle, Absolute time.Duration
	Now            func() time.Time
	Stamps         StampSource
	Poll           time.Duration
	// MFAACR is the acr of a multi-factor (AAL2) sign-in; a session that meets it ends after
	// MFAIdle and MFAAbsolute when they are set and shorter than Idle and Absolute.
	MFAACR               string
	MFAIdle, MFAAbsolute time.Duration

	mu      sync.Mutex
	watched map[[32]byte]*watch
	polling bool
}

const (
	defaultIdle     = 8 * time.Hour
	defaultAbsolute = 7 * 24 * time.Hour
	defaultPoll     = 30 * time.Second
	touchEvery      = time.Minute
)

// NewSessions is Sessions on store with the default limits.
func NewSessions(store SessionStore) *Sessions {
	return &Sessions{Store: store}
}

func (s *Sessions) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Sessions) idle() time.Duration {
	if s.Idle > 0 {
		return s.Idle
	}
	return defaultIdle
}

func (s *Sessions) absolute() time.Duration {
	if s.Absolute > 0 {
		return s.Absolute
	}
	return defaultAbsolute
}

func (s *Sessions) multiFactor(info kernel.AuthInfo) bool {
	return s.MFAACR != "" && info.Satisfies(s.MFAACR)
}

func (s *Sessions) idleOf(info kernel.AuthInfo) time.Duration {
	if !s.multiFactor(info) {
		return s.idle()
	}
	return min(s.idle(), cmp.Or(s.MFAIdle, s.idle()))
}

func (s *Sessions) absoluteOf(info kernel.AuthInfo) time.Duration {
	if !s.multiFactor(info) {
		return s.absolute()
	}
	return min(s.absolute(), cmp.Or(s.MFAAbsolute, s.absolute()))
}

func (s *Sessions) poll() time.Duration {
	if s.Poll > 0 {
		return s.Poll
	}
	return defaultPoll
}

// IDOf is the store id of the cookie secret.
func IDOf(secret string) [32]byte { return sha256.Sum256([]byte(secret)) }

// Start signs in the session from describes and returns the secret for the cookie. ID, Stamp,
// Created, Seen, Expires and Info.Session are filled here; Stamp comes from Stamps when set.
func (s *Sessions) Start(ctx context.Context, from Session) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(b[:])
	sess := from
	sess.ID = IDOf(secret)
	if s.Stamps != nil {
		stamp, err := s.Stamps.Stamp(ctx, from.Principal)
		if err != nil {
			return "", err
		}
		sess.Stamp = stamp
	}
	now := s.now()
	sess.Created, sess.Seen, sess.Expires = now, now, now.Add(s.absoluteOf(sess.Info))
	sess.Info.Session = sess.Handle()
	if err := s.Store.Put(ctx, sess); err != nil {
		return "", err
	}
	return secret, nil
}

// Get reports the live session secret names and marks it seen; it is ErrNoSession when the
// session is unknown or has ended.
func (s *Sessions) Get(ctx context.Context, secret string) (Session, error) {
	id := IDOf(secret)
	sess, err := s.Store.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	now := s.now()
	if s.expired(sess, now) {
		return Session{}, s.drop(ctx, id)
	}
	if s.Stamps != nil {
		stamp, err := s.Stamps.Stamp(ctx, sess.Principal)
		if errors.Is(err, ErrNoSession) {
			if derr := s.Store.Delete(ctx, id); derr != nil {
				return Session{}, derr
			}
			return Session{}, err
		}
		if err != nil {
			return Session{}, err
		}
		if stamp != sess.Stamp {
			return Session{}, s.drop(ctx, id)
		}
	}
	if now.Sub(sess.Seen) >= touchEvery {
		if err := s.Store.Touch(ctx, id, now); err != nil {
			return Session{}, err
		}
		sess.Seen = now
	}
	return sess, nil
}

func (s *Sessions) expired(sess Session, now time.Time) bool {
	return now.After(sess.Expires) || now.Sub(sess.Seen) > s.idleOf(sess.Info)
}

func (s *Sessions) drop(ctx context.Context, id [32]byte) error {
	if err := s.Store.Delete(ctx, id); err != nil {
		return err
	}
	return ErrNoSession
}

// Drop ends the session secret names, if there is one.
func (s *Sessions) Drop(ctx context.Context, secret string) error {
	return s.Store.Delete(ctx, IDOf(secret))
}

// End ends p's session whose Handle is handle and reports whether one ended.
func (s *Sessions) End(ctx context.Context, p kernel.Principal, handle string) (bool, error) {
	list, err := s.Store.BySubject(ctx, p)
	if err != nil {
		return false, err
	}
	for _, sess := range list {
		if sess.Handle() == handle {
			return true, s.Store.Delete(ctx, sess.ID)
		}
	}
	return false, nil
}

// EndSubject ends every session of p and returns how many ended.
func (s *Sessions) EndSubject(ctx context.Context, p kernel.Principal) (int, error) {
	return s.Store.DeleteBySubject(ctx, p)
}

// EndOIDCSubject ends every session the issuer's subject sub signed in, as a back-channel
// logout asks; an empty sub ends none.
func (s *Sessions) EndOIDCSubject(ctx context.Context, sub string) (int, error) {
	if sub == "" {
		return 0, nil
	}
	return s.Store.DeleteByOIDCSubject(ctx, sub)
}

// EndOIDCSession ends every session the OpenID Provider signed in under sid, kept as SID is,
// as a back-channel logout that names a sid asks; an empty sid ends none.
func (s *Sessions) EndOIDCSession(ctx context.Context, sid string) (int, error) {
	if sid == "" {
		return 0, nil
	}
	return s.Store.DeleteByOIDCSession(ctx, sid)
}

// EndOIDCSubjectWithoutSID ends the sessions of the issuer's subject sub that kept no sid, for a
// back-channel logout whose sid matched none; an empty sub ends none. A store that is no
// SIDlessDeleter ends every session of sub instead, more than asked rather than fewer.
func (s *Sessions) EndOIDCSubjectWithoutSID(ctx context.Context, sub string) (int, error) {
	if sub == "" {
		return 0, nil
	}
	if d, ok := s.Store.(SIDlessDeleter); ok {
		return d.DeleteByOIDCSubjectWithoutSID(ctx, sub)
	}
	return s.Store.DeleteByOIDCSubject(ctx, sub)
}

// Of lists p's live sessions, oldest first; ended ones found on the way are removed.
func (s *Sessions) Of(ctx context.Context, p kernel.Principal) ([]Session, error) {
	list, err := s.Store.BySubject(ctx, p)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := list[:0]
	for _, sess := range list {
		if s.expired(sess, now) {
			if err := s.Store.Delete(ctx, sess.ID); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, sess)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out, nil
}

// Sweep removes every session past its absolute limit and returns how many.
func (s *Sessions) Sweep(ctx context.Context) (int, error) {
	return s.Store.Sweep(ctx, s.now())
}

// Authenticator takes a call by the session secret secretOf reads from it; a call
// without one is kernel.ErrNotMine, and one whose session ended is refused as unauthenticated.
func (s *Sessions) Authenticator(secretOf SecretOf) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, call kernel.Call) (context.Context, error) {
		secret := secretOf(call)
		if secret == "" {
			return nil, kernel.ErrNotMine
		}
		sess, err := s.Get(ctx, secret)
		switch {
		case errors.Is(err, ErrNoSession):
			return nil, errors.Join(fault.New(fault.CodeUnauthenticated, "the session has ended; sign in again"), kernel.ErrNotMine)
		case err != nil:
			return nil, err
		}
		ctx = WithGroupsFrom(ctx, sess.Issuer(), sess.Groups)
		return kernel.WithAuthInfo(kernel.WithPrincipal(ctx, sess.Principal), sess.Info), nil
	})
}

type groupsKey struct{}

type sourcedGroups struct {
	source string
	groups []string
}

// WithGroups records the groups the caller's sign-in carried, from the app's own accounts.
func WithGroups(ctx context.Context, groups []string) context.Context {
	return WithGroupsFrom(ctx, "", groups)
}

// WithGroupsFrom records the groups the caller's sign-in carried and where they came from:
// the OpenID Provider's issuer, another named source, or "" for the app's own accounts.
func WithGroupsFrom(ctx context.Context, source string, groups []string) context.Context {
	return context.WithValue(ctx, groupsKey{}, sourcedGroups{source: source, groups: groups})
}

// GroupsFrom is what WithGroups recorded, or nil.
func GroupsFrom(ctx context.Context) []string {
	g, _ := ctx.Value(groupsKey{}).(sourcedGroups)
	return g.groups
}

// GroupSourceFrom is where the groups GroupsFrom reports came from, as WithGroupsFrom named it.
func GroupSourceFrom(ctx context.Context) string {
	g, _ := ctx.Value(groupsKey{}).(sourcedGroups)
	return g.source
}
