package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/auth/identity"
)

// Teams is an identity.TeamStore and RoleBindingStore on db, run through Migrate first. Now is
// the clock expiries are read against, time.Now when nil.
type Teams struct {
	DB  *sqlx.DB
	Now func() time.Time
}

func (s *Teams) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func expiry(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return micro(t)
}

// NewTeams is Teams on db.
func NewTeams(db *sqlx.DB) *Teams { return &Teams{DB: db} }

var (
	_ identity.TeamStore        = (*Teams)(nil)
	_ identity.RoleBindingStore = (*Teams)(nil)
)

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	Rebind(query string) string
}

func (s *Teams) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return onDB(ctx, s.DB).ExecContext(ctx, s.DB.Rebind(query), args...)
}

func (s *Teams) CreateTeam(ctx context.Context, t identity.Team) error {
	res, err := s.exec(ctx, `INSERT INTO scorix_team (id, name, source, issuer) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, t.ID, t.Name, string(t.Source), t.Issuer)
	if err != nil {
		return fmt.Errorf("sqlstore: create team: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: create team: %w", err)
	} else if n == 0 {
		return identity.ErrTeamTaken
	}
	return nil
}

func (s *Teams) team(ctx context.Context, where string, arg any) (identity.Team, error) {
	var (
		t   identity.Team
		src string
	)
	err := onDB(ctx, s.DB).QueryRowContext(ctx, s.DB.Rebind(`SELECT id, name, source, issuer FROM scorix_team WHERE `+where), arg).Scan(&t.ID, &t.Name, &src, &t.Issuer)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return identity.Team{}, identity.ErrNoTeam
	case err != nil:
		return identity.Team{}, fmt.Errorf("sqlstore: get team: %w", err)
	}
	t.Source = identity.TeamSource(src)
	return t, nil
}

func (s *Teams) Team(ctx context.Context, id string) (identity.Team, error) {
	return s.team(ctx, `id = ?`, id)
}

func (s *Teams) TeamByName(ctx context.Context, name string) (identity.Team, error) {
	return s.team(ctx, `name = ? ORDER BY CASE WHEN source = 'manual' THEN 0 ELSE 1 END, issuer LIMIT 1`, name)
}

func (s *Teams) teams(ctx context.Context, query string, args ...any) ([]identity.Team, error) {
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list teams: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.Team{}
	for rows.Next() {
		var (
			t   identity.Team
			src string
		)
		if err := rows.Scan(&t.ID, &t.Name, &src, &t.Issuer); err != nil {
			return nil, fmt.Errorf("sqlstore: list teams: %w", err)
		}
		t.Source = identity.TeamSource(src)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list teams: %w", err)
	}
	return out, nil
}

func (s *Teams) Teams(ctx context.Context) ([]identity.Team, error) {
	return s.teams(ctx, `SELECT id, name, source, issuer FROM scorix_team ORDER BY name, issuer`)
}

func (s *Teams) DeleteTeam(ctx context.Context, id string) error {
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: delete team: %w", err)
	}
	defer func() { _ = rollback() }()
	for _, q := range []string{
		`DELETE FROM scorix_team_member WHERE team_id = ?`,
		`DELETE FROM scorix_role_binding WHERE subject_kind = 'team' AND subject_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, tx.Rebind(q), id); err != nil {
			return fmt.Errorf("sqlstore: delete team: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, tx.Rebind(`DELETE FROM scorix_team WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("sqlstore: delete team: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: delete team: %w", err)
	} else if n == 0 {
		return identity.ErrNoTeam
	}
	if err := commit(); err != nil {
		return fmt.Errorf("sqlstore: delete team: %w", err)
	}
	return nil
}

func addMember(ctx context.Context, db execer, teamID, userID string, source identity.TeamSource) (sql.Result, error) {
	return db.ExecContext(ctx, db.Rebind(`INSERT INTO scorix_team_member (team_id, user_id, source)
SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM scorix_team WHERE id = ?)
ON CONFLICT (team_id, user_id) DO UPDATE SET source = CASE WHEN excluded.source = 'manual' THEN 'manual' ELSE scorix_team_member.source END`),
		teamID, userID, string(source), teamID)
}

func (s *Teams) AddMember(ctx context.Context, teamID, userID string, source identity.TeamSource) error {
	res, err := addMember(ctx, onDB(ctx, s.DB), teamID, userID, source)
	if err != nil {
		return fmt.Errorf("sqlstore: add team member: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlstore: add team member: %w", err)
	} else if n == 0 {
		return identity.ErrNoTeam
	}
	return nil
}

func (s *Teams) RemoveMember(ctx context.Context, teamID, userID string) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_team_member WHERE team_id = ? AND user_id = ?`, teamID, userID); err != nil {
		return fmt.Errorf("sqlstore: remove team member: %w", err)
	}
	return nil
}

func (s *Teams) Members(ctx context.Context, teamID string) ([]identity.TeamMember, error) {
	if _, err := s.Team(ctx, teamID); err != nil {
		return nil, err
	}
	rows, err := onDB(ctx, s.DB).QueryContext(ctx, s.DB.Rebind(`SELECT user_id, source FROM scorix_team_member WHERE team_id = ?`), teamID)
	if err != nil {
		return nil, fmt.Errorf("sqlstore: list team members: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []identity.TeamMember{}
	for rows.Next() {
		m := identity.TeamMember{TeamID: teamID}
		var src string
		if err := rows.Scan(&m.UserID, &src); err != nil {
			return nil, fmt.Errorf("sqlstore: list team members: %w", err)
		}
		m.Source = identity.TeamSource(src)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlstore: list team members: %w", err)
	}
	slices.SortFunc(out, func(a, b identity.TeamMember) int { return strings.Compare(a.UserID, b.UserID) })
	return out, nil
}

func (s *Teams) TeamsOf(ctx context.Context, userID string) ([]identity.Team, error) {
	return s.teams(ctx, `SELECT t.id, t.name, t.source, t.issuer FROM scorix_team t
JOIN scorix_team_member m ON m.team_id = t.id WHERE m.user_id = ? ORDER BY t.name, t.issuer`, userID)
}

func claimTeam(ctx context.Context, tx *sqlx.Tx, issuer, name string, adopt bool) (string, bool, error) {
	var manual int
	if err := tx.QueryRowContext(ctx, tx.Rebind(`SELECT COUNT(*) FROM scorix_team WHERE name = ? AND source = 'manual'`), name).Scan(&manual); err != nil {
		return "", false, err
	}
	if manual > 0 {
		return "", false, nil
	}
	if adopt && issuer != "" {
		if _, err := tx.ExecContext(ctx, tx.Rebind(`UPDATE scorix_team SET issuer = ? WHERE issuer = '' AND name = ? AND source = 'claim'
AND NOT EXISTS (SELECT 1 FROM scorix_team o WHERE o.issuer = ? AND o.name = ?)`), issuer, name, issuer, name); err != nil {
			return "", false, err
		}
	}
	if _, err := tx.ExecContext(ctx, tx.Rebind(`INSERT INTO scorix_team (id, name, source, issuer) VALUES (?, ?, 'claim', ?) ON CONFLICT DO NOTHING`), identity.NewID(), name, issuer); err != nil {
		return "", false, err
	}
	var id, src string
	if err := tx.QueryRowContext(ctx, tx.Rebind(`SELECT id, source FROM scorix_team WHERE issuer = ? AND name = ?`), issuer, name).Scan(&id, &src); err != nil {
		return "", false, err
	}
	return id, identity.TeamSource(src) == identity.TeamClaim, nil
}

func (s *Teams) SyncClaimTeams(ctx context.Context, userID string, claim identity.ClaimGroups) error {
	tx, commit, rollback, err := begin(ctx, s.DB)
	if err != nil {
		return fmt.Errorf("sqlstore: sync claim teams: %w", err)
	}
	defer func() { _ = rollback() }()
	keep := []string{}
	for _, g := range claim.Groups {
		if g == "" {
			continue
		}
		id, ok, err := claimTeam(ctx, tx, claim.Issuer, g, claim.AdoptUntagged)
		if err != nil {
			return fmt.Errorf("sqlstore: sync claim teams: %w", err)
		}
		if !ok {
			continue
		}
		keep = append(keep, id)
		if _, err := addMember(ctx, tx, id, userID, identity.TeamClaim); err != nil {
			return fmt.Errorf("sqlstore: sync claim teams: %w", err)
		}
	}
	query, args, err := sqlx.In(`DELETE FROM scorix_team_member WHERE user_id = ? AND source = 'claim' AND team_id NOT IN (?)
AND team_id IN (SELECT id FROM scorix_team WHERE issuer IN (?, ''))`, userID, append(keep, ""), claim.Issuer)
	if err != nil {
		return fmt.Errorf("sqlstore: sync claim teams: %w", err)
	}
	if _, err := tx.ExecContext(ctx, tx.Rebind(query), args...); err != nil {
		return fmt.Errorf("sqlstore: sync claim teams: %w", err)
	}
	if err := commit(); err != nil {
		return fmt.Errorf("sqlstore: sync claim teams: %w", err)
	}
	return nil
}

func (s *Teams) Bind(ctx context.Context, b identity.RoleBinding) error {
	if _, err := s.exec(ctx, `INSERT INTO scorix_role_binding (subject_kind, subject_id, role, expires_at) VALUES (?, ?, ?, ?)
ON CONFLICT (subject_kind, subject_id, role) DO UPDATE SET expires_at = excluded.expires_at`,
		string(b.SubjectKind), b.SubjectID, b.Role, expiry(b.Expires)); err != nil {
		return fmt.Errorf("sqlstore: bind role: %w", err)
	}
	return nil
}

func (s *Teams) Unbind(ctx context.Context, b identity.RoleBinding) error {
	if _, err := s.exec(ctx, `DELETE FROM scorix_role_binding WHERE subject_kind = ? AND subject_id = ? AND role = ?`,
		string(b.SubjectKind), b.SubjectID, b.Role); err != nil {
		return fmt.Errorf("sqlstore: unbind role: %w", err)
	}
	return nil
}

func (s *Teams) Bindings(ctx context.Context, kind identity.SubjectKind, id string) ([]identity.RoleBinding, error) {
	var rows []struct {
		Role    string `db:"role"`
		Expires int64  `db:"expires_at"`
	}
	if err := onDB(ctx, s.DB).SelectContext(ctx, &rows, s.DB.Rebind(`SELECT role, expires_at FROM scorix_role_binding
WHERE subject_kind = ? AND subject_id = ? AND (expires_at = 0 OR expires_at > ?) ORDER BY role`), string(kind), id, micro(s.now())); err != nil {
		return nil, fmt.Errorf("sqlstore: list role bindings: %w", err)
	}
	out := make([]identity.RoleBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, identity.RoleBinding{SubjectKind: kind, SubjectID: id, Role: r.Role, Expires: fromMicro(r.Expires)})
	}
	slices.SortFunc(out, func(a, b identity.RoleBinding) int { return strings.Compare(a.Role, b.Role) })
	return out, nil
}

func (s *Teams) Holders(ctx context.Context, role string) ([]identity.RoleBinding, error) {
	var rows []struct {
		Kind    string `db:"subject_kind"`
		ID      string `db:"subject_id"`
		Expires int64  `db:"expires_at"`
	}
	if err := onDB(ctx, s.DB).SelectContext(ctx, &rows, s.DB.Rebind(`SELECT subject_kind, subject_id, expires_at FROM scorix_role_binding
WHERE role = ? AND (expires_at = 0 OR expires_at > ?)`), role, micro(s.now())); err != nil {
		return nil, fmt.Errorf("sqlstore: list holders of a role: %w", err)
	}
	out := make([]identity.RoleBinding, 0, len(rows))
	for _, r := range rows {
		out = append(out, identity.RoleBinding{SubjectKind: identity.SubjectKind(r.Kind), SubjectID: r.ID, Role: role, Expires: fromMicro(r.Expires)})
	}
	slices.SortFunc(out, func(a, b identity.RoleBinding) int {
		if c := strings.Compare(string(a.SubjectKind), string(b.SubjectKind)); c != 0 {
			return c
		}
		return strings.Compare(a.SubjectID, b.SubjectID)
	})
	return out, nil
}

func (s *Teams) RolesOf(ctx context.Context, userID string) ([]string, error) {
	var roles []string
	if err := onDB(ctx, s.DB).SelectContext(ctx, &roles, s.DB.Rebind(`SELECT DISTINCT b.role FROM scorix_role_binding b
WHERE (b.expires_at = 0 OR b.expires_at > ?) AND ((b.subject_kind = 'user' AND b.subject_id = ?)
   OR (b.subject_kind = 'team' AND b.subject_id IN (SELECT team_id FROM scorix_team_member WHERE user_id = ?)))`), micro(s.now()), userID, userID); err != nil {
		return nil, fmt.Errorf("sqlstore: roles of user: %w", err)
	}
	slices.Sort(roles)
	return roles, nil
}

// SweepExpired deletes the role bindings whose expiry is at or before now.
func (s *Teams) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	res, err := s.exec(ctx, `DELETE FROM scorix_role_binding WHERE expires_at <> 0 AND expires_at <= ?`, micro(now))
	if err != nil {
		return 0, fmt.Errorf("sqlstore: sweep role bindings: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}
