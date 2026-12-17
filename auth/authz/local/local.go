// Package local is an authz.Engine on scorix's own tables: a permission is held through a
// role bound everywhere, or granted on the resource, on one of its ancestors up to four
// levels up, or on every resource of a type, to the user or to one of its teams.
package local

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
)

// MaxDepth is how many levels of ancestors a grant reaches down through.
const MaxDepth = 4

const maxPlanned = 1000

// The Decision codes Check gives; Params carry permission, role and resource ("type:id").
const (
	ReasonInactive     = "inactive"
	ReasonNoRole       = "no_role"
	ReasonRole         = "role"
	ReasonNoGlobalRole = "no_global_role"
	ReasonRoleOn       = "role_on"
	ReasonNoGrant      = "no_grant"
)

// ErrEverything is a List whose subject may see every resource of the type; Plan says so instead.
var ErrEverything = errors.New("authz/local: the subject may see every resource of this type")

// Stores are what an Engine reads. Users may be nil, and then no user counts as disabled.
type Stores struct {
	Users     identity.UserStore
	Teams     identity.TeamStore
	Bindings  identity.RoleBindingStore
	Relations Relations
}

// Engine is an authz.Engine, Batcher, Lister, Planner and Writer over Stores.
type Engine struct {
	roles   map[string]bool
	holders map[string][]string
	s       Stores
	now     func() time.Time
}

var (
	_ authz.Engine    = (*Engine)(nil)
	_ authz.Batcher   = (*Engine)(nil)
	_ authz.Lister    = (*Engine)(nil)
	_ authz.Planner   = (*Engine)(nil)
	_ authz.Writer    = (*Engine)(nil)
	_ authz.Hierarchy = (*Engine)(nil)
)

var (
	_ authz.Enumerator = (*Engine)(nil)
	_ authz.Sweeper    = (*Engine)(nil)
)

// New is an Engine granting each role's permissions as roles declares them.
func New(roles []authz.Role, s Stores) *Engine {
	e := &Engine{roles: map[string]bool{}, holders: map[string][]string{}, s: s, now: time.Now}
	for _, r := range roles {
		e.roles[r.Name] = true
		for _, p := range r.Permissions {
			e.holders[p] = append(e.holders[p], r.Name)
		}
	}
	return e
}

// NewSQL is an Engine keeping grants and resource parents in db, on the tables Migrate made;
// s gives the users, teams and role bindings identity keeps, and its Relations is replaced.
func NewSQL(roles []authz.Role, db *sqlx.DB, s Stores) *Engine {
	s.Relations = NewSQLRelations(db)
	return New(roles, s)
}

// NewMemory is an Engine on memory stores, returned so the caller can fill them.
func NewMemory(roles []authz.Role) (*Engine, Stores) {
	teams := memory.NewTeams()
	s := Stores{Users: memory.NewUsers(), Teams: teams, Bindings: teams, Relations: NewMemoryRelations()}
	return New(roles, s), s
}

type who struct {
	subjects []Subject
	user     string
	disabled bool
	teams    map[string]string
}

func (e *Engine) who(ctx context.Context, subject authz.Entity) (who, error) {
	if subject.ID == "" || subject.Type == string(kernel.Anonymous) {
		return who{disabled: true}, nil
	}
	if subject.Type == string(identity.SubjectTeam) {
		return who{subjects: []Subject{{identity.SubjectTeam, subject.ID}}}, nil
	}
	w := who{user: subject.ID, subjects: []Subject{{identity.SubjectUser, subject.ID}}, teams: map[string]string{}}
	if e.s.Users != nil {
		u, err := e.s.Users.Get(ctx, subject.ID)
		switch {
		case err == nil && u.Disabled:
			return who{disabled: true}, nil
		case err != nil && !errors.Is(err, identity.ErrNoUser):
			return who{}, err
		}
	}
	teams, err := e.s.Teams.TeamsOf(ctx, subject.ID)
	if err != nil {
		return who{}, err
	}
	for _, t := range teams {
		w.subjects = append(w.subjects, Subject{identity.SubjectTeam, t.ID})
		w.teams[t.ID] = t.Name
	}
	return w, nil
}

func (w who) via(c map[string]any, sub Subject) {
	if sub.Kind != identity.SubjectTeam || w.user == "" {
		return
	}
	c["team"] = sub.ID
	if name := w.teams[sub.ID]; name != "" {
		c["team_name"] = name
	}
}

func expiresIn(c map[string]any, t time.Time) {
	if !t.IsZero() {
		c["expires_at"] = t.UTC().Format(time.RFC3339)
	}
}

func (e *Engine) globalContext(ctx context.Context, w who, role string) (map[string]any, error) {
	c := map[string]any{"role": role, "scope": "global"}
	for _, sub := range w.subjects {
		bs, err := e.s.Bindings.Bindings(ctx, sub.Kind, sub.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			if b.Role == role {
				w.via(c, sub)
				expiresIn(c, b.Expires)
				return c, nil
			}
		}
	}
	return c, nil
}

func scopeOf(g Grant, r authz.Entity) (string, int) {
	switch {
	case g.ResourceType == r.Type && g.ResourceID == r.ID:
		return "resource", 0
	case g.ResourceID == Any:
		return "any", 1
	}
	return "ancestor", 2
}

func (w who) grantContext(g Grant, r authz.Entity) map[string]any {
	scope, _ := scopeOf(g, r)
	c := map[string]any{"role": g.Role, "scope": scope, "resource": g.ResourceType + ":" + g.ResourceID}
	w.via(c, Subject{g.SubjectKind, g.SubjectID})
	expiresIn(c, g.Expires)
	return c
}

func (e *Engine) globalRoles(ctx context.Context, w who) ([]string, error) {
	var out []string
	if w.user != "" {
		rs, err := e.s.Bindings.RolesOf(ctx, w.user)
		if err != nil {
			return nil, err
		}
		return rs, nil
	}
	for _, sub := range w.subjects {
		bs, err := e.s.Bindings.Bindings(ctx, sub.Kind, sub.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			out = append(out, b.Role)
		}
	}
	return out, nil
}

func (e *Engine) holding(action string, roles []string, without string) string {
	for _, r := range roles {
		if r != without && slices.Contains(e.holders[action], r) {
			return r
		}
	}
	return ""
}

func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	return e.CheckWithout(ctx, r, "")
}

// CheckWithout is Check as if the subject did not hold role, everywhere or on any resource.
func (e *Engine) CheckWithout(ctx context.Context, r authz.Request, role string) (authz.Decision, error) {
	w, err := e.who(ctx, r.Subject)
	if err != nil {
		return authz.Decision{}, err
	}
	return e.check(ctx, w, r, role)
}

func (e *Engine) check(ctx context.Context, w who, r authz.Request, without string) (authz.Decision, error) {
	switch {
	case w.disabled:
		return authz.Decision{Reason: "the subject is disabled or anonymous", Code: ReasonInactive}, nil
	case len(e.holders[r.Action]) == 0:
		return authz.Decision{Reason: "no role grants " + r.Action, Code: ReasonNoRole, Params: map[string]string{"permission": r.Action}}, nil
	}
	global, err := e.globalRoles(ctx, w)
	if err != nil {
		return authz.Decision{}, err
	}
	if role := e.holding(r.Action, global, without); role != "" {
		c, err := e.globalContext(ctx, w, role)
		if err != nil {
			return authz.Decision{}, err
		}
		return authz.Decision{Allow: true, Reason: "role " + role, Code: ReasonRole, Params: map[string]string{"role": role}, Context: c}, nil
	}
	if r.Resource.Type == "" || r.Resource.ID == "" {
		return authz.Decision{Reason: "no global role grants " + r.Action, Code: ReasonNoGlobalRole, Params: map[string]string{"permission": r.Action}}, nil
	}
	chain := []authz.Entity{{Type: r.Resource.Type, ID: r.Resource.ID}}
	frontier := chain
	seen := map[ref]bool{refOf(chain[0]): true}
	for range MaxDepth {
		parents, err := e.s.Relations.Parents(ctx, frontier)
		if err != nil {
			return authz.Decision{}, err
		}
		frontier = frontier[:0:0]
		for _, p := range parents {
			if !seen[refOf(p)] {
				seen[refOf(p)] = true
				frontier = append(frontier, p)
				chain = append(chain, p)
			}
		}
		if len(frontier) == 0 {
			break
		}
	}
	grants, err := e.s.Relations.Grants(ctx, w.subjects, chain)
	if err != nil {
		return authz.Decision{}, err
	}
	best, rank := Grant{}, -1
	for _, g := range grants {
		if (without != "" && g.Role == without) || !slices.Contains(e.holders[r.Action], g.Role) {
			continue
		}
		_, gr := scopeOf(g, r.Resource)
		if g.SubjectKind == identity.SubjectTeam {
			gr += 3
		}
		if rank < 0 || gr < rank {
			best, rank = g, gr
		}
	}
	if rank >= 0 {
		on := best.ResourceType + ":" + best.ResourceID
		return authz.Decision{Allow: true, Reason: fmt.Sprintf("role %s on %s", best.Role, on), Code: ReasonRoleOn,
			Params: map[string]string{"role": best.Role, "resource": on}, Context: w.grantContext(best, r.Resource)}, nil
	}
	return authz.Decision{Reason: "no grant of " + r.Action, Code: ReasonNoGrant, Params: map[string]string{"permission": r.Action}}, nil
}

// Permissions is every permission of the roles subject holds everywhere, directly or through
// its teams; none for a disabled or anonymous subject.
func (e *Engine) Permissions(ctx context.Context, subject authz.Entity) ([]string, error) {
	w, err := e.who(ctx, subject)
	if err != nil || w.disabled {
		return []string{}, err
	}
	global, err := e.globalRoles(ctx, w)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for perm, holders := range e.holders {
		if slices.ContainsFunc(global, func(r string) bool { return slices.Contains(holders, r) }) {
			out = append(out, perm)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	subjects := map[ref]who{}
	out := make([]authz.Decision, len(rs))
	for i, r := range rs {
		k := refOf(r.Subject)
		w, ok := subjects[k]
		if !ok {
			var err error
			if w, err = e.who(ctx, r.Subject); err != nil {
				return nil, err
			}
			subjects[k] = w
		}
		d, err := e.check(ctx, w, r, "")
		if err != nil {
			return nil, err
		}
		out[i] = d
	}
	return out, nil
}

func (e *Engine) visible(ctx context.Context, subject authz.Entity, action, typ string) (ids []string, all bool, err error) {
	w, err := e.who(ctx, subject)
	if err != nil || w.disabled || len(e.holders[action]) == 0 {
		return nil, false, err
	}
	global, err := e.globalRoles(ctx, w)
	if err != nil {
		return nil, false, err
	}
	if e.holding(action, global, "") != "" {
		return nil, true, nil
	}
	grants, err := e.s.Relations.Grants(ctx, w.subjects, nil)
	if err != nil {
		return nil, false, err
	}
	found := map[string]bool{}
	seen := map[ref]bool{}
	var frontier []authz.Entity
	for _, g := range grants {
		if !slices.Contains(e.holders[action], g.Role) {
			continue
		}
		if g.ResourceType == typ {
			if g.ResourceID == Any {
				return nil, true, nil
			}
			found[g.ResourceID] = true
		}
		r := ref{g.ResourceType, g.ResourceID}
		if !seen[r] {
			seen[r] = true
			frontier = append(frontier, r.entity())
		}
	}
	for range MaxDepth {
		if len(frontier) == 0 {
			break
		}
		children, err := e.s.Relations.Children(ctx, frontier)
		if err != nil {
			return nil, false, err
		}
		frontier = frontier[:0:0]
		for _, c := range children {
			if c.Type == typ {
				found[c.ID] = true
			}
			if !seen[refOf(c)] {
				seen[refOf(c)] = true
				frontier = append(frontier, c)
			}
		}
	}
	for id := range found {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, false, nil
}

// List pages the ids of resources of typ subject may take action on, in id order; a subject
// that may see all of them is ErrEverything.
func (e *Engine) List(ctx context.Context, subject authz.Entity, action, typ string, page authz.Page) ([]string, authz.Page, error) {
	ids, all, err := e.visible(ctx, subject, action, typ)
	switch {
	case err != nil:
		return nil, authz.Page{}, err
	case all:
		return nil, authz.Page{}, ErrEverything
	}
	start := sort.SearchStrings(ids, page.Token)
	if page.Token != "" && start < len(ids) && ids[start] == page.Token {
		start++
	}
	limit := page.Limit
	if limit <= 0 {
		limit = 100
	}
	end := min(start+limit, len(ids))
	out := append([]string{}, ids[start:end]...)
	if end < len(ids) {
		return out, authz.Page{Token: ids[end-1], Limit: limit}, nil
	}
	return out, authz.Page{}, nil
}

func (e *Engine) Plan(ctx context.Context, subject authz.Entity, action, typ string) (kernel.Filter, error) {
	ids, all, err := e.visible(ctx, subject, action, typ)
	switch {
	case err != nil:
		return kernel.Filter{}, err
	case all:
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	case len(ids) == 0:
		return kernel.Filter{Kind: kernel.FilterNever}, nil
	case len(ids) > maxPlanned:
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	}
	return kernel.Filter{Kind: kernel.FilterIDs, IDs: ids}, nil
}

func (e *Engine) tuple(t authz.Tuple) (Subject, error) {
	if len(e.roles) > 0 && !e.roles[t.Relation] {
		return Subject{}, fmt.Errorf("authz/local: role %q is not declared", t.Relation)
	}
	if t.Resource.Type == "" && t.Resource.ID != "" {
		return Subject{}, fmt.Errorf("authz/local: resource %q names no type, so it is no grant everywhere", t.Resource.ID)
	}
	switch kind := identity.SubjectKind(t.Subject.Type); {
	case t.Subject.ID == "":
		return Subject{}, errors.New("authz/local: a tuple needs a subject id")
	case kind == identity.SubjectUser || kind == identity.SubjectTeam:
		return Subject{kind, t.Subject.ID}, nil
	}
	return Subject{}, fmt.Errorf("authz/local: subject type %q is not user or team", t.Subject.Type)
}

func grantOf(sub Subject, t authz.Tuple) Grant {
	return Grant{SubjectKind: sub.Kind, SubjectID: sub.ID, ResourceType: t.Resource.Type, ResourceID: t.Resource.ID, Role: t.Relation}
}

// Grant gives t.Relation to t.Subject on t.Resource, or everywhere when t.Resource is zero.
func (e *Engine) Grant(ctx context.Context, t authz.Tuple) error {
	sub, err := e.tuple(t)
	if err != nil {
		return err
	}
	if t.Resource.Type == "" {
		return e.s.Bindings.Bind(ctx, identity.RoleBinding{SubjectKind: sub.Kind, SubjectID: sub.ID, Role: t.Relation, Expires: t.Expires})
	}
	if t.Resource.ID == "" {
		return errors.New("authz/local: a grant on a resource needs its id, or * for all of them")
	}
	g := grantOf(sub, t)
	g.Created, g.Expires = e.now(), t.Expires
	if p, ok := kernel.PrincipalFrom(ctx); ok {
		g.CreatedBy = string(p.Kind) + ":" + p.ID
	}
	return e.s.Relations.PutGrant(ctx, g)
}

func (e *Engine) Revoke(ctx context.Context, t authz.Tuple) error {
	sub, err := e.tuple(t)
	if err != nil {
		return err
	}
	if t.Resource.Type == "" {
		return e.s.Bindings.Unbind(ctx, identity.RoleBinding{SubjectKind: sub.Kind, SubjectID: sub.ID, Role: t.Relation})
	}
	return e.s.Relations.DeleteGrant(ctx, grantOf(sub, t))
}

// Tuples pages the resource grants q matches; role bindings everywhere are the RoleBindingStore's.
func (e *Engine) Tuples(ctx context.Context, q authz.TupleQuery) ([]authz.Tuple, string, error) {
	gs, next, err := e.s.Relations.ListGrants(ctx, GrantQuery{
		SubjectKind: identity.SubjectKind(q.Subject.Type), SubjectID: q.Subject.ID,
		ResourceType: q.Resource.Type, ResourceID: q.Resource.ID, Role: q.Relation,
		Cursor: q.Page.Token, Limit: q.Page.Limit,
	})
	if err != nil {
		return nil, "", err
	}
	out := make([]authz.Tuple, len(gs))
	for i, g := range gs {
		out[i] = authz.Tuple{
			Subject:  authz.Entity{Type: string(g.SubjectKind), ID: g.SubjectID},
			Relation: g.Role,
			Resource: authz.Entity{Type: g.ResourceType, ID: g.ResourceID},
			Expires:  g.Expires,
		}
	}
	return out, next, nil
}

// SweepExpired deletes the grants and role bindings whose expiry is at or before now, when
// their stores can; every read already skips them.
func (e *Engine) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	total := 0
	for _, st := range []any{e.s.Relations, e.s.Bindings} {
		if sw, ok := st.(authz.Sweeper); ok {
			n, err := sw.SweepExpired(ctx, now)
			if err != nil {
				return total, err
			}
			total += n
		}
	}
	return total, nil
}

// SetParent records that child sits in parent, so a grant on parent reaches child.
func (e *Engine) SetParent(ctx context.Context, child, parent authz.Entity) error {
	return e.s.Relations.SetParent(ctx, child, parent)
}

func (e *Engine) DeleteParent(ctx context.Context, child, parent authz.Entity) error {
	return e.s.Relations.DeleteParent(ctx, child, parent)
}

func (e *Engine) Parents(ctx context.Context, child authz.Entity) ([]authz.Entity, error) {
	return e.s.Relations.Parents(ctx, []authz.Entity{child})
}

// Subject is an authz.SubjectFunc: p's roles everywhere, its team names and its sign-in's
// groups. A disabled user holds no roles.
func (e *Engine) Subject(ctx context.Context, p kernel.Principal) (map[string]any, error) {
	props := map[string]any{"groups": identity.GroupsFrom(ctx)}
	w, err := e.who(ctx, authz.Entity{Type: string(p.Kind), ID: p.ID})
	if err != nil || w.disabled {
		return props, err
	}
	roles, err := e.globalRoles(ctx, w)
	if err != nil {
		return nil, err
	}
	props["roles"] = roles
	if w.user != "" {
		teams, err := e.s.Teams.TeamsOf(ctx, w.user)
		if err != nil {
			return nil, err
		}
		names := make([]string, len(teams))
		for i, t := range teams {
			names[i] = t.Name
		}
		props["teams"] = names
	}
	return props, nil
}
