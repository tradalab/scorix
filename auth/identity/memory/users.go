package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type sourceKey struct{ source, subject string }

const (
	throttleSweepAt     = 4096
	throttleForgetAfter = 24 * time.Hour
)

// Users is a UserStore, CredentialStore and InviteStore in this process only.
type Users struct {
	mu        sync.Mutex
	byID      map[string]identity.User
	sources   map[sourceKey]string
	passwords map[string]string
	throttles map[string]identity.Throttle
	invites   map[[32]byte]identity.Invite
	resets    map[[32]byte]identity.PasswordReset
	buried    map[sourceKey]identity.Tombstone
}

// NewUsers is an empty Users.
func NewUsers() *Users {
	return &Users{
		byID:      map[string]identity.User{},
		sources:   map[sourceKey]string{},
		passwords: map[string]string{},
		throttles: map[string]identity.Throttle{},
		invites:   map[[32]byte]identity.Invite{},
		resets:    map[[32]byte]identity.PasswordReset{},
		buried:    map[sourceKey]identity.Tombstone{},
	}
}

var (
	_ identity.UserStore       = (*Users)(nil)
	_ identity.SourceLister    = (*Users)(nil)
	_ identity.CredentialStore = (*Users)(nil)
	_ identity.InviteStore     = (*Users)(nil)
	_ identity.AccountStore    = (*Users)(nil)

	_ identity.PasswordRehasher = (*Users)(nil)
	_ identity.SessionRestamper = (*Sessions)(nil)
)

func cloneUser(u identity.User) (identity.User, error) {
	if u.ExpiresAt != nil {
		at := *u.ExpiresAt
		u.ExpiresAt = &at
	}
	if u.Attributes == nil {
		return u, nil
	}
	b, err := json.Marshal(u.Attributes)
	if err != nil {
		return identity.User{}, err
	}
	u.Attributes = nil
	if err := json.Unmarshal(b, &u.Attributes); err != nil {
		return identity.User{}, err
	}
	return u, nil
}

func (m *Users) loginTakenLocked(login, by string) bool {
	for id, u := range m.byID {
		if u.Login == login && id != by {
			return true
		}
	}
	return false
}

func (m *Users) Create(_ context.Context, u identity.User) error {
	u, err := cloneUser(u)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[u.ID]; ok {
		return fmt.Errorf("identity: a user with id %q exists", u.ID)
	}
	if m.loginTakenLocked(u.Login, "") {
		return identity.ErrLoginTaken
	}
	m.byID[u.ID] = u
	return nil
}

func (m *Users) Get(_ context.Context, id string) (identity.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[id]
	if !ok {
		return identity.User{}, identity.ErrNoUser
	}
	return cloneUser(u)
}

func (m *Users) ByLogin(_ context.Context, login string) (identity.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.byID {
		if u.Login == login {
			return cloneUser(u)
		}
	}
	return identity.User{}, identity.ErrNoUser
}

func (m *Users) BySource(_ context.Context, source, subject string) (identity.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[m.sources[sourceKey{source, subject}]]
	if !ok {
		return identity.User{}, identity.ErrNoUser
	}
	return cloneUser(u)
}

func (m *Users) Link(_ context.Context, userID, source, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[userID]; !ok {
		return identity.ErrNoUser
	}
	k := sourceKey{source, subject}
	if owner, ok := m.sources[k]; ok && owner != userID {
		return identity.ErrSourceTaken
	}
	m.sources[k] = userID
	return nil
}

func (m *Users) Sources(_ context.Context, userID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []string{}
	for k, owner := range m.sources {
		if owner == userID && !slices.Contains(out, k.source) {
			out = append(out, k.source)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (m *Users) Unlink(_ context.Context, source, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sources, sourceKey{source, subject})
	return nil
}

func (m *Users) Update(_ context.Context, u identity.User) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.replaceLocked(u)
}

func (m *Users) Edit(_ context.Context, id string, change func(*identity.User) error) (identity.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.byID[id]
	if !ok {
		return identity.User{}, identity.ErrNoUser
	}
	u, err := cloneUser(old)
	if err != nil {
		return identity.User{}, err
	}
	if err := change(&u); err != nil {
		return identity.User{}, err
	}
	u.ID = id
	if err := m.replaceLocked(u); err != nil {
		return identity.User{}, err
	}
	return cloneUser(m.byID[id])
}

func (m *Users) replaceLocked(u identity.User) error {
	u, err := cloneUser(u)
	if err != nil {
		return err
	}
	old, ok := m.byID[u.ID]
	if !ok {
		return identity.ErrNoUser
	}
	if m.loginTakenLocked(u.Login, u.ID) {
		return identity.ErrLoginTaken
	}
	u.LastSignIn = old.LastSignIn
	u.ClaimRoles = old.ClaimRoles
	m.byID[u.ID] = u
	return nil
}

// SetClaimRoles records the roles userID's last sign-in mapped to; an unknown user is identity.ErrNoUser.
func (m *Users) SetClaimRoles(_ context.Context, userID string, roles []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[userID]
	if !ok {
		return identity.ErrNoUser
	}
	u.ClaimRoles = slices.Clone(roles)
	m.byID[userID] = u
	return nil
}

func (m *Users) SetLastSignIn(_ context.Context, userID string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[userID]
	if !ok {
		return identity.ErrNoUser
	}
	u.LastSignIn = at
	m.byID[userID] = u
	return nil
}

func (m *Users) List(_ context.Context, q identity.UserQuery) ([]identity.User, string, error) {
	after, err := q.After()
	if err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	var all []identity.User
	for _, u := range m.byID {
		if matches(q, u) && u.Login > after {
			all = append(all, u)
		}
	}
	m.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].Login < all[j].Login })
	limit := q.PageLimit()
	next := ""
	if len(all) > limit {
		all = all[:limit]
		next = identity.CursorAfter(all[limit-1].Login)
	}
	out := make([]identity.User, 0, len(all))
	for _, u := range all {
		c, err := cloneUser(u)
		if err != nil {
			return nil, "", err
		}
		out = append(out, c)
	}
	return out, next, nil
}

func matches(q identity.UserQuery, u identity.User) bool {
	if q.Disabled != nil && u.Disabled != *q.Disabled {
		return false
	}
	return q.Prefix == "" || strings.HasPrefix(u.Login, q.Prefix) || strings.HasPrefix(u.Email, q.Prefix)
}

func (m *Users) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[id]
	if !ok {
		return identity.ErrNoUser
	}
	delete(m.byID, id)
	delete(m.passwords, id)
	for k, r := range m.resets {
		if r.UserID == id {
			delete(m.resets, k)
		}
	}
	for k, owner := range m.sources {
		if owner == id {
			m.buried[k] = identity.Tombstone{Source: k.source, Subject: k.subject, UserID: id, Login: u.Login, Deleted: time.UnixMicro(time.Now().UnixMicro())}
			delete(m.sources, k)
		}
	}
	return nil
}

func (m *Users) Tombstone(_ context.Context, source, subject string) (identity.Tombstone, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.buried[sourceKey{source, subject}]
	if !ok {
		return identity.Tombstone{}, identity.ErrNoTombstone
	}
	return t, nil
}

func (m *Users) Tombstones(context.Context) ([]identity.Tombstone, error) {
	m.mu.Lock()
	out := make([]identity.Tombstone, 0, len(m.buried))
	for _, t := range m.buried {
		out = append(out, t)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Subject < out[j].Subject
	})
	return out, nil
}

func (m *Users) LiftTombstone(_ context.Context, source, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := sourceKey{source, subject}
	if _, ok := m.buried[k]; !ok {
		return identity.ErrNoTombstone
	}
	delete(m.buried, k)
	return nil
}

func (m *Users) Count(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byID), nil
}

func (m *Users) Password(_ context.Context, userID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	phc, ok := m.passwords[userID]
	if !ok {
		return "", identity.ErrNoPassword
	}
	return phc, nil
}

func (m *Users) SetPassword(_ context.Context, userID, phc string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[userID]; !ok {
		return identity.ErrNoUser
	}
	m.passwords[userID] = phc
	return nil
}

func (m *Users) RehashPassword(_ context.Context, userID, old, phc string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now, ok := m.passwords[userID]; !ok || now != old {
		return false, nil
	}
	m.passwords[userID] = phc
	return true, nil
}

func (m *Users) Throttle(_ context.Context, key string) (identity.Throttle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.throttles[key], nil
}

func (m *Users) Fail(_ context.Context, key string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.throttles) >= throttleSweepAt {
		for k, old := range m.throttles {
			if at.Sub(old.Last) > throttleForgetAfter {
				delete(m.throttles, k)
			}
		}
	}
	t := m.throttles[key]
	if t.Fails == 0 {
		t.First = at
	}
	t.Fails++
	t.Last = at
	m.throttles[key] = t
	return nil
}

func (m *Users) Clear(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.throttles, key)
	return nil
}

func (m *Users) PutInvite(_ context.Context, inv identity.Invite) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv.Roles = slices.Clone(inv.Roles)
	m.invites[inv.TokenHash] = inv
	return nil
}

func (m *Users) ConsumeInvite(_ context.Context, tokenHash [32]byte, now time.Time) (identity.Invite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv, ok := m.invites[tokenHash]
	if !ok || !inv.Used.IsZero() || !now.Before(inv.Expires) {
		return identity.Invite{}, identity.ErrNoInvite
	}
	inv.Used = now
	m.invites[tokenHash] = inv
	inv.Roles = slices.Clone(inv.Roles)
	return inv, nil
}

func (m *Users) SweepInvites(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, inv := range m.invites {
		if !inv.Used.IsZero() || !now.Before(inv.Expires) {
			delete(m.invites, k)
			n++
		}
	}
	return n, nil
}

func (m *Users) Invites(_ context.Context, now time.Time) ([]identity.Invite, error) {
	m.mu.Lock()
	out := []identity.Invite{}
	for _, inv := range m.invites {
		if inv.Used.IsZero() && now.Before(inv.Expires) {
			inv.Roles = slices.Clone(inv.Roles)
			out = append(out, inv)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Expires.Equal(out[j].Expires) {
			return out[i].Expires.Before(out[j].Expires)
		}
		return string(out[i].TokenHash[:]) < string(out[j].TokenHash[:])
	})
	return out, nil
}

func (m *Users) DropInvite(_ context.Context, tokenHash [32]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.invites[tokenHash]; !ok {
		return identity.ErrNoInvite
	}
	delete(m.invites, tokenHash)
	return nil
}

func (m *Users) PutReset(_ context.Context, r identity.PasswordReset) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resets[r.TokenHash] = r
	return nil
}

func (m *Users) ConsumeReset(_ context.Context, tokenHash [32]byte, now time.Time) (identity.PasswordReset, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.resets[tokenHash]
	if !ok || !r.Used.IsZero() || !now.Before(r.Expires) {
		return identity.PasswordReset{}, identity.ErrNoReset
	}
	r.Used = now
	m.resets[tokenHash] = r
	return r, nil
}

func (m *Users) DropResets(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, r := range m.resets {
		if r.UserID == userID {
			delete(m.resets, k)
		}
	}
	return nil
}

func (m *Users) SweepResets(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, r := range m.resets {
		if !r.Used.IsZero() || !now.Before(r.Expires) {
			delete(m.resets, k)
			n++
		}
	}
	return n, nil
}
