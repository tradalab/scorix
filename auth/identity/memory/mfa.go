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

type factorKey struct{ userID, kind string }

// MFA is an MFAStore in this process only.
type MFA struct {
	mu       sync.Mutex
	factors  map[factorKey]identity.Factor
	recovery map[string][]identity.RecoveryCode
}

// NewMFA is an empty MFA.
func NewMFA() *MFA {
	return &MFA{factors: map[factorKey]identity.Factor{}, recovery: map[string][]identity.RecoveryCode{}}
}

var _ identity.MFAStore = (*MFA)(nil)

func cloneFactor(f identity.Factor) identity.Factor {
	f.Secret = slices.Clone(f.Secret)
	return f
}

func (m *MFA) PutFactor(_ context.Context, f identity.Factor) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.factors[factorKey{f.UserID, f.Kind}] = cloneFactor(f)
	return nil
}

func (m *MFA) Factor(_ context.Context, userID, kind string) (identity.Factor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.factors[factorKey{userID, kind}]
	if !ok {
		return identity.Factor{}, identity.ErrNoFactor
	}
	return cloneFactor(f), nil
}

func (m *MFA) Factors(_ context.Context, userID string) ([]identity.Factor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []identity.Factor{}
	for k, f := range m.factors {
		if k.userID == userID {
			out = append(out, cloneFactor(f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

func (m *MFA) AdvanceStep(_ context.Context, userID, kind string, step int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := factorKey{userID, kind}
	f, ok := m.factors[k]
	switch {
	case !ok:
		return identity.ErrNoFactor
	case step <= f.LastStep:
		return identity.ErrStepUsed
	}
	f.LastStep = step
	m.factors[k] = f
	return nil
}

func (m *MFA) DeleteFactor(_ context.Context, userID, kind string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.factors, factorKey{userID, kind})
	return nil
}

func (m *MFA) SetRecoveryCodes(_ context.Context, userID string, hashes [][]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	codes := make([]identity.RecoveryCode, 0, len(hashes))
	for _, h := range hashes {
		codes = append(codes, identity.RecoveryCode{Hash: slices.Clone(h)})
	}
	m.recovery[userID] = codes
	return nil
}

func (m *MFA) RecoveryCodes(_ context.Context, userID string) ([]identity.RecoveryCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := slices.Clone(m.recovery[userID])
	if out == nil {
		out = []identity.RecoveryCode{}
	}
	return out, nil
}

func (m *MFA) UseRecoveryCode(_ context.Context, userID string, hash []byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, c := range m.recovery[userID] {
		if bytes.Equal(c.Hash, hash) && c.Used.IsZero() {
			m.recovery[userID][i].Used = at
			return nil
		}
	}
	return identity.ErrNoRecoveryCode
}

func (m *MFA) DeleteFactors(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.factors {
		if k.userID == userID {
			delete(m.factors, k)
		}
	}
	delete(m.recovery, userID)
	return nil
}

func (m *MFA) WithTOTP(_ context.Context, userIDs []string) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	for _, id := range userIDs {
		if _, ok := m.factors[factorKey{id, identity.FactorTOTP}]; ok {
			out[id] = true
		}
	}
	return out, nil
}
