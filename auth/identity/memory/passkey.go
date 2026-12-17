package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"bytes"
	"context"
	"slices"
	"sort"
	"sync"
	"time"
)

// Passkeys is a PasskeyStore in this process only.
type Passkeys struct {
	mu   sync.Mutex
	byID map[string]identity.Passkey
}

// NewPasskeys is an empty Passkeys.
func NewPasskeys() *Passkeys { return &Passkeys{byID: map[string]identity.Passkey{}} }

var _ identity.PasskeyStore = (*Passkeys)(nil)

func clonePasskey(p identity.Passkey) identity.Passkey {
	p.CredentialID = bytes.Clone(p.CredentialID)
	p.PublicKey = bytes.Clone(p.PublicKey)
	p.AAGUID = bytes.Clone(p.AAGUID)
	p.Transports = slices.Clone(p.Transports)
	if p.Transports == nil {
		p.Transports = []string{}
	}
	return p
}

func (m *Passkeys) Put(_ context.Context, p identity.Passkey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[string(p.CredentialID)]; ok {
		return identity.ErrPasskeyTaken
	}
	m.byID[string(p.CredentialID)] = clonePasskey(p)
	return nil
}

func (m *Passkeys) List(_ context.Context, userID string) ([]identity.Passkey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []identity.Passkey{}
	for _, p := range m.byID {
		if p.UserID == userID {
			out = append(out, clonePasskey(p))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return bytes.Compare(out[i].CredentialID, out[j].CredentialID) < 0
	})
	return out, nil
}

func (m *Passkeys) ByCredentialID(_ context.Context, credentialID []byte) (identity.Passkey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[string(credentialID)]
	if !ok {
		return identity.Passkey{}, identity.ErrNoPasskey
	}
	return clonePasskey(p), nil
}

func (m *Passkeys) UpdateSignCount(_ context.Context, credentialID []byte, count uint32, backupState bool, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[string(credentialID)]
	switch {
	case !ok:
		return identity.ErrNoPasskey
	case count <= p.SignCount && (count != 0 || p.SignCount != 0):
		return identity.ErrSignCountStale
	}
	p.SignCount, p.BackupState, p.LastUsed = count, backupState, at
	m.byID[string(credentialID)] = p
	return nil
}

func (m *Passkeys) Rename(_ context.Context, userID string, credentialID []byte, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[string(credentialID)]
	if !ok || p.UserID != userID {
		return identity.ErrNoPasskey
	}
	p.Label = label
	m.byID[string(credentialID)] = p
	return nil
}

func (m *Passkeys) Delete(_ context.Context, userID string, credentialID []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byID[string(credentialID)]
	if !ok || p.UserID != userID {
		return identity.ErrNoPasskey
	}
	delete(m.byID, string(credentialID))
	return nil
}

func (m *Passkeys) DeleteAll(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, p := range m.byID {
		if p.UserID == userID {
			delete(m.byID, k)
			n++
		}
	}
	return n, nil
}

func (m *Passkeys) Count(_ context.Context, userIDs []string) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for _, p := range m.byID {
		if slices.Contains(userIDs, p.UserID) {
			out[p.UserID]++
		}
	}
	return out, nil
}
