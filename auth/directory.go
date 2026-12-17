package auth

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tradalab/scorix/app"
	pb "github.com/tradalab/scorix/auth/authpb"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

const (
	defaultDirectoryLimit = 10
	maxDirectoryLimit     = 20
)

// DirectoryEntry is a user (Login set) or a team (Name set) as a sharing dialog shows it:
// never attributes, and Email only when the search query is a prefix of it.
type DirectoryEntry struct {
	Kind, ID, Login, Name, DisplayName, Email string
}

// Ref is a global holder of a role: a user bound to it directly (Kind identity.SubjectUser) or a
// team whose members hold it through the team (Kind identity.SubjectTeam). Expires is zero when
// the binding never ends.
type Ref struct {
	Kind    identity.SubjectKind
	ID      string
	Expires time.Time
}

// Directory reads the app's users and teams for a handler and never changes them. User, Team and
// Members return identity.ErrNoUser and identity.ErrNoTeam for an unknown id. Holders returns
// ErrNoBindings when the store keeps no bindings. Holders and Members skip disabled users.
type Directory interface {
	User(ctx context.Context, id string) (identity.User, error)
	Team(ctx context.Context, id string) (identity.Team, error)
	Search(ctx context.Context, query string, limit int) ([]DirectoryEntry, error)
	Holders(ctx context.Context, role string) ([]Ref, error)
	Members(ctx context.Context, teamID string) ([]identity.User, error)
}

// Directory is nil before the app starts and when it keeps no users (SCORIX_WEB_LOCAL unset).
// Search finds enabled users and teams by prefix, at most 20, as sys:auth:directory:search does.
func (a *appAuth) Directory() Directory {
	w := a.web()
	if w.dir == nil || w.stores.Teams == nil {
		return nil
	}
	return appDirectory{users: w.dir, teams: w.stores.Teams, bindings: w.stores.Bindings}
}

type appDirectory struct {
	users    identity.UserStore
	teams    identity.TeamStore
	bindings identity.RoleBindingStore
}

func (d appDirectory) User(ctx context.Context, id string) (identity.User, error) {
	return d.users.Get(ctx, id)
}

func (d appDirectory) Team(ctx context.Context, id string) (identity.Team, error) {
	return d.teams.Team(ctx, id)
}

func (d appDirectory) Holders(ctx context.Context, role string) ([]Ref, error) {
	if role == "" {
		return nil, fault.New(fault.CodeInvalid, "holders of a role need the role's name")
	}
	if d.bindings == nil {
		return nil, ErrNoBindings
	}
	bs, err := d.bindings.Holders(ctx, role)
	if err != nil {
		return nil, err
	}
	out := make([]Ref, 0, len(bs))
	for _, b := range bs {
		if b.SubjectKind == identity.SubjectUser {
			_, ok, err := d.enabled(ctx, b.SubjectID)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		out = append(out, Ref{Kind: b.SubjectKind, ID: b.SubjectID, Expires: b.Expires})
	}
	return out, nil
}

func (d appDirectory) Members(ctx context.Context, teamID string) ([]identity.User, error) {
	if _, err := d.teams.Team(ctx, teamID); err != nil {
		return nil, err
	}
	ms, err := d.teams.Members(ctx, teamID)
	if err != nil {
		return nil, err
	}
	out := make([]identity.User, 0, len(ms))
	for _, m := range ms {
		u, ok, err := d.enabled(ctx, m.UserID)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, u)
		}
	}
	return out, nil
}

func (d appDirectory) enabled(ctx context.Context, id string) (identity.User, bool, error) {
	u, err := d.users.Get(ctx, id)
	switch {
	case errors.Is(err, identity.ErrNoUser):
		return identity.User{}, false, nil
	case err != nil:
		return identity.User{}, false, err
	}
	return u, !u.Disabled, nil
}

func (d appDirectory) Search(ctx context.Context, query string, limit int) ([]DirectoryEntry, error) {
	if query == "" {
		return nil, fault.New(fault.CodeInvalid, "a directory search needs a query")
	}
	switch {
	case limit <= 0:
		limit = defaultDirectoryLimit
	case limit > maxDirectoryLimit:
		limit = maxDirectoryLimit
	}
	enabled := false
	users, _, err := d.users.List(ctx, identity.UserQuery{Prefix: query, Disabled: &enabled, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]DirectoryEntry, 0, limit)
	for _, u := range users {
		e := DirectoryEntry{Kind: string(identity.SubjectUser), ID: u.ID, Login: u.Login, DisplayName: u.Name}
		if e.DisplayName == "" {
			e.DisplayName = u.Login
		}
		if strings.HasPrefix(u.Email, query) {
			e.Email = u.Email
		}
		out = append(out, e)
	}
	teams, err := d.teams.Teams(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range teams {
		if strings.HasPrefix(t.Name, query) {
			out = append(out, DirectoryEntry{Kind: string(identity.SubjectTeam), ID: t.ID, Name: t.Name, DisplayName: t.Name})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].DisplayName < out[j].DisplayName })
	return out[:min(len(out), limit)], nil
}

func (a *appAuth) registerDirectoryCommands() {
	registerUserCommand(a, func() *pb.SearchDirectoryRequest { return &pb.SearchDirectoryRequest{} }, userCommand[*pb.SearchDirectoryRequest]{
		name: "sys:auth:directory:search", rule: kernel.Rule{Effect: kernel.EffectReadonly, Permission: app.PermDirectoryRead},
		run: func(ctx context.Context, _ *web.Accounts, req *pb.SearchDirectoryRequest) (proto.Message, error) {
			d := a.Directory()
			if d == nil {
				return nil, fault.New(fault.CodeUnavailable, "this app keeps no teams; set SCORIX_WEB_LOCAL=1 with the sqlx module")
			}
			found, err := d.Search(ctx, req.GetQuery(), int(req.GetLimit()))
			if err != nil {
				return nil, err
			}
			out := &pb.SearchDirectoryResponse{Entries: []*pb.DirectoryEntry{}}
			for _, e := range found {
				out.Entries = append(out.Entries, &pb.DirectoryEntry{Kind: e.Kind, Id: e.ID, Login: e.Login, Name: e.Name, DisplayName: e.DisplayName, Email: e.Email})
			}
			return out, nil
		},
	})
}
