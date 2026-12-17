package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"slices"
	"sort"
	"sync"
	"time"
)

// Tokens is a TokenStore in this process only.
type Tokens struct {
	mu     sync.Mutex
	byHash map[[32]byte]identity.Token
}

// NewTokens is an empty Tokens.
func NewTokens() *Tokens { return &Tokens{byHash: map[[32]byte]identity.Token{}} }

var _ identity.TokenStore = (*Tokens)(nil)

func cloneToken(t identity.Token) identity.Token {
	t.Abilities = slices.Clone(t.Abilities)
	if t.Abilities == nil {
		t.Abilities = []string{}
	}
	return t
}

func (m *Tokens) PutToken(_ context.Context, t identity.Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byHash[t.Hash] = cloneToken(t)
	return nil
}

func (m *Tokens) Token(_ context.Context, hash [32]byte) (identity.Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.byHash[hash]
	if !ok {
		return identity.Token{}, identity.ErrNoToken
	}
	return cloneToken(t), nil
}

func (m *Tokens) Tokens(_ context.Context, userID string) ([]identity.Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []identity.Token{}
	for _, t := range m.byHash {
		if t.UserID == userID {
			out = append(out, cloneToken(t))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out, nil
}

func (m *Tokens) Touch(_ context.Context, hash [32]byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.byHash[hash]; ok && at.After(t.LastUsed) {
		t.LastUsed = at
		m.byHash[hash] = t
	}
	return nil
}

func (m *Tokens) DeleteToken(_ context.Context, hash [32]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byHash[hash]; !ok {
		return identity.ErrNoToken
	}
	delete(m.byHash, hash)
	return nil
}

func (m *Tokens) DeleteTokens(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for h, t := range m.byHash {
		if t.UserID == userID {
			delete(m.byHash, h)
			n++
		}
	}
	return n, nil
}
