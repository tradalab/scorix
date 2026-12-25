package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/oauth"
	"github.com/tradalab/scorix/observe"
)

const (
	kindOIDC      = "oidc"
	kindLocal     = "local"
	kindEnroll    = "enroll"
	kindPasskey   = "passkey"
	kindMagic     = "magic"
	kindMagicLink = "magic.link"
	kindMFAOwn    = "mfa.own"
	kindSetup     = "setup"
)

func pendingKey(k [32]byte) string { return hex.EncodeToString(k[:]) }

func newPendingStore(s *Server) identity.PendingStore {
	if s.opts.Pending != nil {
		return s.opts.Pending
	}
	m := memory.NewPending()
	m.Now = s.now
	return m
}

func (s *Server) pendingStore() identity.PendingStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pend
}

func (s *Server) keepPending(ctx context.Context, kind, key, ip string, evict bool, expires time.Time, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.pendingStore().Put(ctx, identity.Pending{Kind: kind, Key: key, IP: ip, Value: b, Expires: expires, Evict: evict})
}

func loadPending[T any](ctx context.Context, s *Server, kind, key string, take bool) (T, identity.Pending, bool) {
	var v T
	store := s.pendingStore()
	read := store.Get
	if take {
		read = store.Take
	}
	p, err := read(ctx, kind, key, s.now())
	if err == nil {
		err = json.Unmarshal(p.Value, &v)
	}
	if err != nil {
		if !errors.Is(err, identity.ErrNoPending) {
			observe.Log(ctx).Warn("web: a pending sign-in step could not be read", "kind", kind, "err", err)
		}
		return v, identity.Pending{}, false
	}
	return v, p, true
}

// KeepMFAEnrolment keeps secret, the TOTP secret userID has not confirmed yet, until expires in
// the pending store every replica sees, replacing an earlier one; identity.ErrPendingFull when
// identity.PendingLimit enrolments are waiting.
func (s *Server) KeepMFAEnrolment(ctx context.Context, userID string, secret []byte, expires time.Time) error {
	return s.keepPending(ctx, kindMFAOwn, userID, "", false, expires, secret)
}

// MFAEnrolment is the secret KeepMFAEnrolment kept for userID, false when there is none or it expired.
func (s *Server) MFAEnrolment(ctx context.Context, userID string) ([]byte, bool) {
	secret, _, ok := loadPending[[]byte](ctx, s, kindMFAOwn, userID, false)
	return secret, ok && len(secret) > 0
}

// DropMFAEnrolment forgets the enrolment of userID once it is confirmed.
func (s *Server) DropMFAEnrolment(ctx context.Context, userID string) {
	s.dropPending(ctx, kindMFAOwn, userID)
}

func (s *Server) dropPending(ctx context.Context, kind, key string) {
	if err := s.pendingStore().Delete(ctx, kind, key); err != nil {
		observe.Log(ctx).Warn("web: a pending sign-in step could not be dropped", "kind", kind, "err", err)
	}
}

type localWire struct {
	UserID  string      `json:"user"`
	Next    string      `json:"next"`
	Link    *oidcSignIn `json:"link,omitempty"`
	Step    string      `json:"step"`
	First   []string    `json:"first,omitempty"`
	Stamp   string      `json:"stamp,omitempty"`
	Expires time.Time   `json:"expires"`
}

func (p pendingLocal) MarshalJSON() ([]byte, error) {
	return json.Marshal(localWire{p.userID, p.to.next, p.to.link, p.step, p.first, p.stamp, p.expires})
}

func (p *pendingLocal) UnmarshalJSON(b []byte) error {
	var w localWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*p = pendingLocal{userID: w.UserID, to: arrival{next: w.Next, link: w.Link}, step: w.Step, first: w.First, stamp: w.Stamp, expires: w.Expires}
	return nil
}

type enrollWire struct {
	UserID      string       `json:"user"`
	Secret      []byte       `json:"secret"`
	URI         string       `json:"uri"`
	Next        string       `json:"next"`
	Keep        string       `json:"keep,omitempty"`
	Pending     string       `json:"pending,omitempty"`
	FromPending bool         `json:"from_pending,omitempty"`
	First       pendingLocal `json:"first"`
	Expires     time.Time    `json:"expires"`
}

func (e enrolling) MarshalJSON() ([]byte, error) {
	return json.Marshal(enrollWire{e.userID, e.secret, e.uri, e.next, e.keep, hex.EncodeToString(e.pending[:]), e.fromPending, e.first, e.expires})
}

func (e *enrolling) UnmarshalJSON(b []byte) error {
	var w enrollWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*e = enrolling{userID: w.UserID, secret: w.Secret, uri: w.URI, next: w.Next, keep: w.Keep, fromPending: w.FromPending, first: w.First, expires: w.Expires}
	_, err := hex.Decode(e.pending[:], []byte(w.Pending))
	return err
}

type ceremonyWire struct {
	Kind    string    `json:"kind"`
	UserID  string    `json:"user,omitempty"`
	State   []byte    `json:"state"`
	IP      string    `json:"ip,omitempty"`
	Expires time.Time `json:"expires"`
}

func (c ceremony) MarshalJSON() ([]byte, error) {
	return json.Marshal(ceremonyWire{c.kind, c.userID, c.state, c.ip, c.expires})
}

func (c *ceremony) UnmarshalJSON(b []byte) error {
	var w ceremonyWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*c = ceremony{kind: w.Kind, userID: w.UserID, state: w.State, ip: w.IP, expires: w.Expires}
	return nil
}

type oidcWire struct {
	Provider string        `json:"provider"`
	Req      oauth.Request `json:"req"`
	Fresh    bool          `json:"fresh,omitempty"`
	Next     string        `json:"next"`
	IP       string        `json:"ip,omitempty"`
	Expires  time.Time     `json:"expires"`
}

func oidcKey(state string) string { return pendingKey(sha256.Sum256([]byte(state))) }

func (s *Server) keepOIDC(ctx context.Context, state string, p pendingOIDC) error {
	return s.keepPending(ctx, kindOIDC, oidcKey(state), p.ip, true, p.expires,
		oidcWire{Provider: p.p.cfg.Name, Req: p.req, Fresh: p.fresh, Next: p.next, IP: p.ip, Expires: p.expires})
}

func (s *Server) takeOIDC(ctx context.Context, state string) (pendingOIDC, bool) {
	w, _, ok := loadPending[oidcWire](ctx, s, kindOIDC, oidcKey(state), true)
	if !ok {
		return pendingOIDC{}, false
	}
	for _, p := range s.providers {
		if p.cfg.Name == w.Provider {
			return pendingOIDC{p: p, req: w.Req, fresh: w.Fresh, next: w.Next, ip: w.IP, expires: w.Expires}, true
		}
	}
	return pendingOIDC{}, false
}

type magicWire struct {
	UserID  string    `json:"user,omitempty"`
	Stamp   string    `json:"stamp,omitempty"`
	Address string    `json:"address,omitempty"`
	Code    string    `json:"code"`
	Next    string    `json:"next"`
	Expires time.Time `json:"expires"`
	Token   string    `json:"token"`
	Browser string    `json:"browser"`
}

func magicHash(v string) string { return pendingKey(sha256.Sum256([]byte(v))) }

func (s *Server) loadMagic(ctx context.Context, browser [32]byte, take bool) (*magicRequest, bool) {
	w, p, ok := loadPending[magicWire](ctx, s, kindMagic, pendingKey(browser), take)
	if !ok {
		return nil, false
	}
	req := &magicRequest{userID: w.UserID, stamp: w.Stamp, address: w.Address, code: w.Code, next: w.Next, expires: w.Expires, attempts: p.Attempts, browser: browser}
	if _, err := hex.Decode(req.token[:], []byte(w.Token)); err != nil {
		return nil, false
	}
	return req, true
}

func (s *Server) takeMagicLink(ctx context.Context, token [32]byte) (*magicRequest, bool) {
	browser, _, ok := loadPending[string](ctx, s, kindMagicLink, pendingKey(token), true)
	var key [32]byte
	if !ok {
		return nil, false
	}
	if _, err := hex.Decode(key[:], []byte(browser)); err != nil {
		return nil, false
	}
	return s.loadMagic(ctx, key, true)
}

func (s *Server) failMagic(ctx context.Context, req *magicRequest) int {
	n, err := s.pendingStore().Fail(ctx, kindMagic, pendingKey(req.browser))
	if err != nil {
		return magicAttempts
	}
	return n
}
