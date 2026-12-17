package identity

import (
	"context"
	"errors"
	"time"
)

// TeamSource is how a team or a membership came to be: made by an admin, or from a sign-in's
// groups claim. SyncClaimTeams only ever changes what came from a claim.
type TeamSource string

const (
	TeamManual TeamSource = "manual"
	TeamClaim  TeamSource = "claim"
)

// Team is a named set of users that role bindings and grants can name instead of each user.
// Issuer is the OpenID Provider a claim team's groups come from, empty for a manual team and for
// a claim team made before teams were keyed by issuer.
type Team struct {
	ID, Name string
	Source   TeamSource
	Issuer   string
}

// ClaimGroups are the groups one sign-in at Issuer claimed. AdoptUntagged lets a claim team with
// no issuer and a group's name become Issuer's; set it only when Issuer is the one provider.
type ClaimGroups struct {
	Issuer        string
	Groups        []string
	AdoptUntagged bool
}

// TeamMember is one user in one team.
type TeamMember struct {
	TeamID, UserID string
	Source         TeamSource
}

// SubjectKind is what a RoleBinding names: one user, or every member of a team.
type SubjectKind string

const (
	SubjectUser SubjectKind = "user"
	SubjectTeam SubjectKind = "team"
)

// RoleBinding gives Role to a user or a team everywhere, not on one resource, until Expires
// when it is set.
type RoleBinding struct {
	SubjectKind SubjectKind
	SubjectID   string
	Role        string
	Expires     time.Time
}

var (
	// ErrNoTeam is a team id or name a TeamStore does not hold.
	ErrNoTeam = errors.New("identity: no such team")
	// ErrTeamTaken is a CreateTeam whose id or name another team already has.
	ErrTeamTaken = errors.New("identity: the team name is taken")
)

// TeamStore keeps teams and members, sorted by name and user id; a manual membership stays
// manual. SyncClaimTeams joins one claim team per group and issuer, never a manual team, and
// drops the user's other claim memberships of that issuer. TeamByName prefers a manual team.
type TeamStore interface {
	CreateTeam(ctx context.Context, t Team) error
	Team(ctx context.Context, id string) (Team, error)
	TeamByName(ctx context.Context, name string) (Team, error)
	Teams(ctx context.Context) ([]Team, error)
	DeleteTeam(ctx context.Context, id string) error
	AddMember(ctx context.Context, teamID, userID string, source TeamSource) error
	RemoveMember(ctx context.Context, teamID, userID string) error
	Members(ctx context.Context, teamID string) ([]TeamMember, error)
	TeamsOf(ctx context.Context, userID string) ([]Team, error)
	SyncClaimTeams(ctx context.Context, userID string, claim ClaimGroups) error
}

// RoleBindingStore keeps global role bindings; Bind is idempotent and sets the expiry, Unbind of
// an unknown one is nil. RolesOf is every role userID holds directly or through its teams, sorted;
// Holders is every binding of role. Expired bindings are never returned.
type RoleBindingStore interface {
	Bind(ctx context.Context, b RoleBinding) error
	Unbind(ctx context.Context, b RoleBinding) error
	Bindings(ctx context.Context, kind SubjectKind, id string) ([]RoleBinding, error)
	RolesOf(ctx context.Context, userID string) ([]string, error)
	Holders(ctx context.Context, role string) ([]RoleBinding, error)
}
