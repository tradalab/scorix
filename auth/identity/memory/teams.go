package memory

import (
	"github.com/tradalab/scorix/auth/identity"

	"context"
	"slices"
	"sort"
	"sync"
	"time"
)

type memberKey struct{ teamID, userID string }

type bindingKey struct {
	kind identity.SubjectKind
	id   string
	role string
}

// Teams is a TeamStore and RoleBindingStore in this process only. Now is the clock
// expiries are read against, time.Now when nil.
type Teams struct {
	Now func() time.Time

	mu       sync.Mutex
	teams    map[string]identity.Team
	members  map[memberKey]identity.TeamSource
	bindings map[bindingKey]time.Time
}

// NewTeams is an empty Teams.
func NewTeams() *Teams {
	return &Teams{teams: map[string]identity.Team{}, members: map[memberKey]identity.TeamSource{}, bindings: map[bindingKey]time.Time{}}
}

func (m *Teams) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func live(expires, now time.Time) bool { return expires.IsZero() || now.Before(expires) }

var (
	_ identity.TeamStore        = (*Teams)(nil)
	_ identity.RoleBindingStore = (*Teams)(nil)
)

func (m *Teams) byNameLocked(name string) (identity.Team, bool) {
	var (
		best  identity.Team
		found bool
	)
	for _, t := range m.teams {
		if t.Name != name {
			continue
		}
		if !found || t.Source == identity.TeamManual || (best.Source != identity.TeamManual && t.Issuer < best.Issuer) {
			best, found = t, true
		}
	}
	return best, found
}

func (m *Teams) keyedLocked(issuer, name string) (identity.Team, bool) {
	for _, t := range m.teams {
		if t.Issuer == issuer && t.Name == name {
			return t, true
		}
	}
	return identity.Team{}, false
}

func (m *Teams) CreateTeam(_ context.Context, t identity.Team) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teams[t.ID]; ok {
		return identity.ErrTeamTaken
	}
	if _, ok := m.keyedLocked(t.Issuer, t.Name); ok {
		return identity.ErrTeamTaken
	}
	m.teams[t.ID] = t
	return nil
}

func (m *Teams) Team(_ context.Context, id string) (identity.Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.teams[id]
	if !ok {
		return identity.Team{}, identity.ErrNoTeam
	}
	return t, nil
}

func (m *Teams) TeamByName(_ context.Context, name string) (identity.Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.byNameLocked(name)
	if !ok {
		return identity.Team{}, identity.ErrNoTeam
	}
	return t, nil
}

func sortTeams(ts []identity.Team) []identity.Team {
	sort.Slice(ts, func(i, j int) bool { return ts[i].Name < ts[j].Name })
	return ts
}

func (m *Teams) Teams(_ context.Context) ([]identity.Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]identity.Team, 0, len(m.teams))
	for _, t := range m.teams {
		out = append(out, t)
	}
	return sortTeams(out), nil
}

func (m *Teams) DeleteTeam(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teams[id]; !ok {
		return identity.ErrNoTeam
	}
	delete(m.teams, id)
	for k := range m.members {
		if k.teamID == id {
			delete(m.members, k)
		}
	}
	for b := range m.bindings {
		if b.kind == identity.SubjectTeam && b.id == id {
			delete(m.bindings, b)
		}
	}
	return nil
}

func (m *Teams) AddMember(_ context.Context, teamID, userID string, source identity.TeamSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teams[teamID]; !ok {
		return identity.ErrNoTeam
	}
	m.addLocked(memberKey{teamID, userID}, source)
	return nil
}

func (m *Teams) addLocked(k memberKey, source identity.TeamSource) {
	if have, ok := m.members[k]; ok && (have == identity.TeamManual || source == identity.TeamClaim) {
		return
	}
	m.members[k] = source
}

func (m *Teams) RemoveMember(_ context.Context, teamID, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.members, memberKey{teamID, userID})
	return nil
}

func (m *Teams) Members(_ context.Context, teamID string) ([]identity.TeamMember, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teams[teamID]; !ok {
		return nil, identity.ErrNoTeam
	}
	out := []identity.TeamMember{}
	for k, src := range m.members {
		if k.teamID == teamID {
			out = append(out, identity.TeamMember{TeamID: teamID, UserID: k.userID, Source: src})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out, nil
}

func (m *Teams) TeamsOf(_ context.Context, userID string) ([]identity.Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []identity.Team{}
	for k := range m.members {
		if k.userID == userID {
			out = append(out, m.teams[k.teamID])
		}
	}
	return sortTeams(out), nil
}

func (m *Teams) claimTeamLocked(issuer, name string, adopt bool) (identity.Team, bool) {
	for _, t := range m.teams {
		if t.Source == identity.TeamManual && t.Name == name {
			return identity.Team{}, false
		}
	}
	if t, ok := m.keyedLocked(issuer, name); ok {
		return t, t.Source == identity.TeamClaim
	}
	if t, ok := m.keyedLocked("", name); ok && adopt && t.Source == identity.TeamClaim {
		t.Issuer = issuer
		m.teams[t.ID] = t
		return t, true
	}
	t := identity.Team{ID: identity.NewID(), Name: name, Source: identity.TeamClaim, Issuer: issuer}
	m.teams[t.ID] = t
	return t, true
}

func (m *Teams) SyncClaimTeams(_ context.Context, userID string, claim identity.ClaimGroups) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]bool{}
	for _, g := range claim.Groups {
		if g == "" {
			continue
		}
		t, ok := m.claimTeamLocked(claim.Issuer, g, claim.AdoptUntagged)
		if !ok {
			continue
		}
		want[t.ID] = true
		m.addLocked(memberKey{t.ID, userID}, identity.TeamClaim)
	}
	for k, src := range m.members {
		issuer := m.teams[k.teamID].Issuer
		if k.userID == userID && src == identity.TeamClaim && !want[k.teamID] && (issuer == claim.Issuer || issuer == "") {
			delete(m.members, k)
		}
	}
	return nil
}

func (m *Teams) Bind(_ context.Context, b identity.RoleBinding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bindings[bindingKey{b.SubjectKind, b.SubjectID, b.Role}] = b.Expires
	return nil
}

func (m *Teams) Unbind(_ context.Context, b identity.RoleBinding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.bindings, bindingKey{b.SubjectKind, b.SubjectID, b.Role})
	return nil
}

func (m *Teams) Bindings(_ context.Context, kind identity.SubjectKind, id string) ([]identity.RoleBinding, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []identity.RoleBinding{}
	for b, exp := range m.bindings {
		if b.kind == kind && b.id == id && live(exp, now) {
			out = append(out, identity.RoleBinding{SubjectKind: b.kind, SubjectID: b.id, Role: b.role, Expires: exp})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Role < out[j].Role })
	return out, nil
}

func (m *Teams) Holders(_ context.Context, role string) ([]identity.RoleBinding, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []identity.RoleBinding{}
	for b, exp := range m.bindings {
		if b.role == role && live(exp, now) {
			out = append(out, identity.RoleBinding{SubjectKind: b.kind, SubjectID: b.id, Role: b.role, Expires: exp})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SubjectKind != out[j].SubjectKind {
			return out[i].SubjectKind < out[j].SubjectKind
		}
		return out[i].SubjectID < out[j].SubjectID
	})
	return out, nil
}

func (m *Teams) RolesOf(_ context.Context, userID string) ([]string, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for b, exp := range m.bindings {
		if !live(exp, now) {
			continue
		}
		held := b.kind == identity.SubjectUser && b.id == userID
		if b.kind == identity.SubjectTeam {
			_, held = m.members[memberKey{b.id, userID}]
		}
		if held && !slices.Contains(out, b.role) {
			out = append(out, b.role)
		}
	}
	slices.Sort(out)
	return out, nil
}

// SweepExpired deletes the role bindings whose expiry is at or before now.
func (m *Teams) SweepExpired(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for b, exp := range m.bindings {
		if !live(exp, now) {
			delete(m.bindings, b)
			n++
		}
	}
	return n, nil
}
