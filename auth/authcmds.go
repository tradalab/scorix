package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tradalab/scorix/app"
	pb "github.com/tradalab/scorix/auth/authpb"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/identity/totp"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

const (
	codeUnimplemented = "unimplemented"
	defaultPage       = 50
	maxPage           = 500
)

func pageOf[T any](items []T, key func(T) string, cursor string, limit int32) ([]T, string, error) {
	n := int(limit)
	switch {
	case n <= 0:
		n = defaultPage
	case n > maxPage:
		n = maxPage
	}
	sort.SliceStable(items, func(i, j int) bool { return key(items[i]) < key(items[j]) })
	start := 0
	if cursor != "" {
		after, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(after) == 0 {
			return nil, "", fault.New(fault.CodeInvalid, "the list cursor is not valid; start again without one")
		}
		start = sort.Search(len(items), func(i int) bool { return key(items[i]) > string(after) })
	}
	end := min(start+n, len(items))
	next := ""
	if end < len(items) {
		next = base64.RawURLEncoding.EncodeToString([]byte(key(items[end-1])))
	}
	return items[start:end], next, nil
}

func (a *appAuth) identityStores() (identity.Stores, error) {
	st := a.web().stores
	if st.Teams == nil || st.Bindings == nil {
		return identity.Stores{}, fault.New(fault.CodeUnavailable, "this app keeps no teams or roles; set SCORIX_WEB_LOCAL=1 with the sqlx module")
	}
	return st, nil
}

func personOf(ctx context.Context) (kernel.Principal, error) {
	p, ok := kernel.PrincipalFrom(ctx)
	if !ok || (p.Kind != kernel.User && p.Kind != kernel.Service) || p == app.LocalPrincipal() {
		return p, fault.New(fault.CodeInvalid, "only a signed-in user of this app's directory has tokens and second factors")
	}
	return p, nil
}

func subjectOf(kind, id string) (identity.SubjectKind, error) {
	k := identity.SubjectKind(kind)
	if (k != identity.SubjectUser && k != identity.SubjectTeam) || id == "" {
		return "", fault.Errorf(fault.CodeInvalid, "subject_kind %q must be user or team, with a subject_id", kind)
	}
	return k, nil
}

func (a *appAuth) checkRole(role string) error {
	roles, _ := a.declaredRoles()
	for _, r := range roles {
		if r.Name == role {
			return nil
		}
	}
	return fault.Errorf(fault.CodeInvalid, "role %q is not declared by this app; sys:auth:roles:list names them", role)
}

func (a *appAuth) checkRoles(roles, held []string) error {
	for _, r := range roles {
		if r == "" || slices.Contains(held, r) {
			continue
		}
		if err := a.checkRole(r); err != nil {
			return err
		}
	}
	return nil
}

func tokenReply(t identity.Token) *pb.AccessToken {
	out := &pb.AccessToken{Id: hex.EncodeToString(t.Hash[:]), UserId: t.UserID, Name: t.Name, Abilities: t.Abilities, Created: timestamppb.New(t.Created)}
	if !t.Expires.IsZero() {
		out.Expires = timestamppb.New(t.Expires)
	}
	if !t.LastUsed.IsZero() {
		out.LastUsed = timestamppb.New(t.LastUsed)
	}
	return out
}

func (a *appAuth) tokensOf(ctx context.Context, userID, cursor string, limit int32) (*pb.ListTokensResponse, error) {
	st := a.web().stores
	if st.Tokens == nil {
		return nil, fault.New(fault.CodeUnavailable, "this app keeps no access tokens; set SCORIX_WEB_LOCAL=1 with the sqlx module")
	}
	all, err := st.Tokens.Tokens(ctx, userID)
	if err != nil {
		return nil, err
	}
	page, next, err := pageOf(all, func(t identity.Token) string { return hex.EncodeToString(t.Hash[:]) }, cursor, limit)
	if err != nil {
		return nil, err
	}
	out := &pb.ListTokensResponse{NextCursor: next, Tokens: []*pb.AccessToken{}}
	for _, t := range page {
		out.Tokens = append(out.Tokens, tokenReply(t))
	}
	return out, nil
}

func auditQuery(req *pb.ListAuditRequest) identity.AuditQuery {
	q := identity.AuditQuery{ActorKind: req.GetActorKind(), ActorID: req.GetActorId(), Procedure: req.GetProcedure(),
		ResourceType: req.GetResourceType(), ResourceID: req.GetResourceId(), Cursor: req.GetCursor(), Limit: int(req.GetLimit()),
		ActorLogin: req.GetActorLogin(), ClientIP: req.GetClientIp(), Credential: req.GetCredential(), TargetKind: req.GetTargetKind(),
		TargetID: req.GetTargetId(), TargetLogin: req.GetTargetLogin()}
	if req.Since != nil {
		q.Since = req.GetSince().AsTime()
	}
	if req.Until != nil {
		q.Until = req.GetUntil().AsTime()
	}
	return q
}

func auditReply(r identity.AuditRecord) *pb.AuditEntry {
	return &pb.AuditEntry{Id: r.ID, At: timestamppb.New(r.At), ActorKind: r.ActorKind, ActorId: r.ActorID, Act: r.Act, Via: r.Via,
		Procedure: r.Procedure, ResourceType: r.ResourceType, ResourceId: r.ResourceID, Decision: r.Decision,
		DurationMs: r.DurationMS, ErrorCode: r.ErrorCode, Request: r.Request, ActorLogin: r.ActorLogin, ActorName: r.ActorName,
		ClientIp: r.ClientIP, UserAgent: r.UserAgent, Credential: r.Credential, TargetKind: r.TargetKind, TargetId: r.TargetID, TargetLogin: r.TargetLogin}
}

func (a *appAuth) auditLog() (*auditlog.AuditLog, error) {
	if log := a.web().auditLog; log != nil {
		return log, nil
	}
	return nil, fault.New(fault.CodeUnavailable, "this app keeps no audit log in its database; set SCORIX_WEB_LOCAL=1 with the sqlx module")
}

func (a *appAuth) grantWriter() (authz.Writer, error) {
	if g := a.web().grants; g != nil {
		return g, nil
	}
	return nil, fault.Errorf(codeUnimplemented, "resource grants are not available: %v", errNoWriter)
}

func (a *appAuth) mfa() (*identity.MFA, error) {
	if l := a.web().login; l != nil {
		if m := l.MFA(); m != nil {
			return m, nil
		}
	}
	return nil, fault.New(fault.CodeUnavailable, "this app keeps no second factors; set SCORIX_WEB_LOCAL=1 with the sqlx module")
}

func (a *appAuth) recoveryCodes(ctx context.Context, m *identity.MFA, userID string) (*pb.RecoveryCodesResponse, error) {
	codes, hashes, err := identity.NewRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if err := m.Store.SetRecoveryCodes(ctx, userID, hashes); err != nil {
		return nil, err
	}
	return &pb.RecoveryCodesResponse{Codes: codes}, nil
}

func (a *appAuth) registerAccessCommands() {
	read := func(perm string) kernel.Rule { return kernel.Rule{Effect: kernel.EffectReadonly, Permission: perm} }
	write := func(e kernel.Effect) kernel.Rule {
		return kernel.Rule{Effect: e, Permission: app.PermRolesGrant, Audit: true, MaxAge: a.lifetimes().AdminMaxAge, Agent: kernel.AgentDeny}
	}
	a.registerTeamCommands(read(app.PermRolesGrant), write)
	a.registerRoleCommands(read(app.PermRolesGrant), write)
	a.registerTokenCommands()
	a.registerMFACommands()
	a.registerPasskeyCommands()
	a.registerAuditCommands()
	a.registerDirectoryCommands()
	a.registerExplainCommand()
}

func (a *appAuth) registerTeamCommands(read kernel.Rule, write func(kernel.Effect) kernel.Rule) {
	registerUserCommand(a, func() *pb.ListTeamsRequest { return &pb.ListTeamsRequest{} }, userCommand[*pb.ListTeamsRequest]{
		name: "sys:auth:teams:list", rule: read,
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListTeamsRequest) (proto.Message, error) {
			st, err := a.identityStores()
			if err != nil {
				return nil, err
			}
			all, err := st.Teams.Teams(ctx)
			if err != nil {
				return nil, err
			}
			page, next, err := pageOf(all, func(t identity.Team) string { return t.Name }, req.GetCursor(), req.GetLimit())
			if err != nil {
				return nil, err
			}
			out := &pb.ListTeamsResponse{NextCursor: next, Teams: []*pb.Team{}}
			for _, t := range page {
				out.Teams = append(out.Teams, &pb.Team{Id: t.ID, Name: t.Name, Source: string(t.Source), Issuer: t.Issuer})
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.CreateTeamRequest { return &pb.CreateTeamRequest{} }, userCommand[*pb.CreateTeamRequest]{
		name: "sys:auth:teams:create", rule: write(kernel.EffectMutating),
		target: func(_ context.Context, r *pb.CreateTeamRequest) (web.Action, web.Target, error) {
			if r.GetName() == "" {
				return "", web.Target{}, fault.New(fault.CodeInvalid, "a team needs a name")
			}
			return web.ActCreateTeam, web.Target{Kind: web.TargetTeam, ID: r.GetName()}, nil
		},
		run: func(ctx context.Context, acc *web.Accounts, req *pb.CreateTeamRequest) (proto.Message, error) {
			t, err := acc.CreateTeam(ctx, req.GetName())
			if err != nil {
				return nil, err
			}
			return &pb.Team{Id: t.ID, Name: t.Name, Source: string(t.Source), Issuer: t.Issuer}, nil
		},
	})
	registerUserCommand(a, func() *pb.DeleteTeamRequest { return &pb.DeleteTeamRequest{} }, userCommand[*pb.DeleteTeamRequest]{
		name: "sys:auth:teams:delete", rule: write(kernel.EffectDestructive),
		target: on(web.ActDeleteTeam, func(r *pb.DeleteTeamRequest) web.Target { return web.Target{Kind: web.TargetTeam, ID: r.GetId()} }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.DeleteTeamRequest) (proto.Message, error) {
			return &pb.DeleteTeamResponse{}, acc.DeleteTeam(ctx, req.GetId())
		},
	})
	registerUserCommand(a, func() *pb.ListTeamMembersRequest { return &pb.ListTeamMembersRequest{} }, userCommand[*pb.ListTeamMembersRequest]{
		name: "sys:auth:teams:members", rule: read,
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListTeamMembersRequest) (proto.Message, error) {
			st, err := a.identityStores()
			if err != nil {
				return nil, err
			}
			if _, err := st.Teams.Team(ctx, req.GetTeamId()); err != nil {
				return nil, err
			}
			all, err := st.Teams.Members(ctx, req.GetTeamId())
			if err != nil {
				return nil, err
			}
			page, next, err := pageOf(all, func(m identity.TeamMember) string { return m.UserID }, req.GetCursor(), req.GetLimit())
			if err != nil {
				return nil, err
			}
			out := &pb.ListTeamMembersResponse{NextCursor: next, Members: []*pb.TeamMember{}}
			for _, m := range page {
				out.Members = append(out.Members, &pb.TeamMember{UserId: m.UserID, Source: string(m.Source)})
			}
			return out, nil
		},
	})
	member := func(r *pb.TeamMemberRequest) web.Target {
		if r.GetUserId() == "" {
			return web.Target{}
		}
		return web.Target{Kind: web.TargetTeam, ID: r.GetTeamId(), Member: r.GetUserId()}
	}
	registerUserCommand(a, func() *pb.TeamMemberRequest { return &pb.TeamMemberRequest{} }, userCommand[*pb.TeamMemberRequest]{
		name: "sys:auth:teams:addMember", rule: write(kernel.EffectIdempotent), target: on(web.ActAddMember, member),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.TeamMemberRequest) (proto.Message, error) {
			return &pb.TeamMemberResponse{}, acc.AddMember(ctx, req.GetTeamId(), req.GetUserId())
		},
	})
	registerUserCommand(a, func() *pb.TeamMemberRequest { return &pb.TeamMemberRequest{} }, userCommand[*pb.TeamMemberRequest]{
		name: "sys:auth:teams:removeMember", rule: write(kernel.EffectIdempotent), target: on(web.ActRemoveMember, member),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.TeamMemberRequest) (proto.Message, error) {
			return &pb.TeamMemberResponse{}, acc.RemoveMember(ctx, req.GetTeamId(), req.GetUserId())
		},
	})
}

func grantReply(t authz.Tuple) *pb.ResourceGrant {
	return &pb.ResourceGrant{SubjectKind: t.Subject.Type, SubjectId: t.Subject.ID, Role: t.Relation, ResourceType: t.Resource.Type, ResourceId: t.Resource.ID,
		ExpiresAt: expiresReply(t.Expires)}
}

func expiresReply(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func expiresOf(ts *timestamppb.Timestamp) (time.Time, error) {
	if ts == nil {
		return time.Time{}, nil
	}
	if err := ts.CheckValid(); err != nil {
		return time.Time{}, fault.Errorf(fault.CodeInvalid, "expires_at is not a time: %v", err)
	}
	at := ts.AsTime()
	if !at.After(time.Now()) {
		return time.Time{}, fault.New(fault.CodeInvalid, "expires_at is not in the future; revoke the grant instead")
	}
	return at, nil
}

func grantFault(err error) error {
	if errors.Is(err, authz.ErrNoExpiry) {
		return fault.Errorf(codeUnimplemented, "%v", err)
	}
	return err
}

func (a *appAuth) registerRoleCommands(read kernel.Rule, write func(kernel.Effect) kernel.Rule) {
	registerUserCommand(a, func() *pb.ListRolesRequest { return &pb.ListRolesRequest{} }, userCommand[*pb.ListRolesRequest]{
		name: "sys:auth:roles:list", rule: read,
		run: func(context.Context, *web.Accounts, *pb.ListRolesRequest) (proto.Message, error) {
			roles, super := a.declaredRoles()
			out := &pb.ListRolesResponse{Superuser: super, Roles: []*pb.AuthRole{}}
			for _, r := range roles {
				out.Roles = append(out.Roles, &pb.AuthRole{Name: r.Name, Permissions: slices.Clone(r.Permissions), Description: r.Description})
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.ListBindingsRequest { return &pb.ListBindingsRequest{} }, userCommand[*pb.ListBindingsRequest]{
		name: "sys:auth:bindings:list", rule: read,
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListBindingsRequest) (proto.Message, error) {
			st, err := a.identityStores()
			if err != nil {
				return nil, err
			}
			kind, err := subjectOf(req.GetSubjectKind(), req.GetSubjectId())
			if err != nil {
				return nil, err
			}
			all, err := st.Bindings.Bindings(ctx, kind, req.GetSubjectId())
			if err != nil {
				return nil, err
			}
			page, next, err := pageOf(all, func(b identity.RoleBinding) string { return b.Role }, req.GetCursor(), req.GetLimit())
			if err != nil {
				return nil, err
			}
			out := &pb.ListBindingsResponse{NextCursor: next, Bindings: []*pb.RoleBinding{}}
			for _, b := range page {
				out.Bindings = append(out.Bindings, &pb.RoleBinding{SubjectKind: string(b.SubjectKind), SubjectId: b.SubjectID, Role: b.Role, ExpiresAt: expiresReply(b.Expires)})
			}
			return out, nil
		},
	})
	bindingTarget := func(act web.Action) func(context.Context, *pb.RoleBinding) (web.Action, web.Target, error) {
		return func(_ context.Context, r *pb.RoleBinding) (web.Action, web.Target, error) {
			kind, err := subjectOf(r.GetSubjectKind(), r.GetSubjectId())
			return act, web.Target{Kind: web.TargetBinding, Subject: kind, ID: r.GetSubjectId(), Roles: []string{r.GetRole()}}, err
		}
	}
	registerUserCommand(a, func() *pb.RoleBinding { return &pb.RoleBinding{} }, userCommand[*pb.RoleBinding]{
		name: "sys:auth:bindings:grant", rule: write(kernel.EffectIdempotent), target: bindingTarget(web.ActBind),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.RoleBinding) (proto.Message, error) {
			b := identity.RoleBinding{SubjectKind: identity.SubjectKind(req.GetSubjectKind()), SubjectID: req.GetSubjectId(), Role: req.GetRole()}
			if err := a.checkRole(b.Role); err != nil {
				return nil, err
			}
			var err error
			if b.Expires, err = expiresOf(req.GetExpiresAt()); err != nil {
				return nil, err
			}
			return &pb.BindingResponse{}, acc.Bind(ctx, b)
		},
	})
	registerUserCommand(a, func() *pb.RoleBinding { return &pb.RoleBinding{} }, userCommand[*pb.RoleBinding]{
		name: "sys:auth:bindings:revoke", rule: write(kernel.EffectIdempotent), target: bindingTarget(web.ActUnbind),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.RoleBinding) (proto.Message, error) {
			b := identity.RoleBinding{SubjectKind: identity.SubjectKind(req.GetSubjectKind()), SubjectID: req.GetSubjectId(), Role: req.GetRole()}
			return &pb.BindingResponse{}, acc.Unbind(ctx, b)
		},
	})
	grantRead, grantWrite := read, write
	if a.host.SharePermission != "" {
		grantRead.Permission = ""
		grantWrite = func(e kernel.Effect) kernel.Rule {
			r := write(e)
			r.Permission = ""
			return r
		}
	}
	registerUserCommand(a, func() *pb.ListGrantsRequest { return &pb.ListGrantsRequest{} }, userCommand[*pb.ListGrantsRequest]{
		name: "sys:auth:grants:list", rule: grantRead,
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListGrantsRequest) (proto.Message, error) {
			g, err := a.grantWriter()
			if err != nil {
				return nil, err
			}
			if _, err := a.mayShare(ctx, req.GetResourceType(), req.GetResourceId()); err != nil {
				return nil, err
			}
			ts, next, err := g.Tuples(ctx, authz.TupleQuery{
				Subject: authz.Entity{Type: req.GetSubjectKind(), ID: req.GetSubjectId()}, Relation: req.GetRole(),
				Resource: authz.Entity{Type: req.GetResourceType(), ID: req.GetResourceId()},
				Page:     authz.Page{Token: req.GetCursor(), Limit: int(req.GetLimit())},
			})
			if err != nil {
				return nil, fault.Errorf(fault.CodeInvalid, "the grants cannot be listed: %v", err)
			}
			out := &pb.ListGrantsResponse{NextCursor: next, Grants: []*pb.ResourceGrant{}}
			for _, t := range ts {
				out.Grants = append(out.Grants, grantReply(t))
			}
			return out, nil
		},
	})
	grantTarget := func(act web.Action) func(context.Context, *pb.ResourceGrant) (web.Action, web.Target, error) {
		return func(_ context.Context, r *pb.ResourceGrant) (web.Action, web.Target, error) {
			if _, err := a.grantWriter(); err != nil {
				return "", web.Target{}, err
			}
			kind, err := subjectOf(r.GetSubjectKind(), r.GetSubjectId())
			if err != nil {
				return "", web.Target{}, err
			}
			if r.GetResourceType() == "" || r.GetResourceId() == "" {
				return "", web.Target{}, fault.New(fault.CodeInvalid, `a grant names resource_type and resource_id, "*" for every resource of the type`)
			}
			return act, web.Target{Kind: web.TargetGrant, Subject: kind, ID: r.GetSubjectId(), Roles: []string{r.GetRole()},
				Resource: kernel.Resource{Type: r.GetResourceType(), ID: r.GetResourceId()}}, nil
		}
	}
	resource := func(grant bool) func(ctx context.Context, acc *web.Accounts, req *pb.ResourceGrant) (proto.Message, error) {
		return func(ctx context.Context, acc *web.Accounts, req *pb.ResourceGrant) (proto.Message, error) {
			g, err := a.grantWriter()
			if err != nil {
				return nil, err
			}
			kind := identity.SubjectKind(req.GetSubjectKind())
			t := authz.Tuple{Subject: authz.Entity{Type: req.GetSubjectKind(), ID: req.GetSubjectId()}, Relation: req.GetRole(),
				Resource: authz.Entity{Type: req.GetResourceType(), ID: req.GetResourceId()}}
			if grant {
				if err := a.checkRole(t.Relation); err != nil {
					return nil, err
				}
				if t.Expires, err = expiresOf(req.GetExpiresAt()); err != nil {
					return nil, err
				}
				if err = g.Grant(ctx, t); err != nil {
					return nil, grantFault(err)
				}
				a.forgetDecisions()
				return &pb.GrantResponse{}, nil
			}
			sharing, err := a.mayShare(ctx, t.Resource.Type, t.Resource.ID)
			if err != nil {
				return nil, err
			}
			held, err := holdsGrant(ctx, g, t)
			if err != nil {
				return nil, grantFault(err)
			}
			if err := g.Revoke(ctx, t); err != nil {
				return nil, grantFault(err)
			}
			a.forgetDecisions()
			if sharing || !held {
				return &pb.GrantResponse{}, nil
			}
			return &pb.GrantResponse{}, acc.RestampSubject(ctx, kind, t.Subject.ID)
		}
	}
	registerUserCommand(a, func() *pb.ResourceGrant { return &pb.ResourceGrant{} }, userCommand[*pb.ResourceGrant]{
		name: "sys:auth:grants:grant", rule: grantWrite(kernel.EffectIdempotent), target: grantTarget(web.ActGrant), run: resource(true),
	})
	registerUserCommand(a, func() *pb.ResourceGrant { return &pb.ResourceGrant{} }, userCommand[*pb.ResourceGrant]{
		name: "sys:auth:grants:revoke", rule: grantWrite(kernel.EffectIdempotent), target: grantTarget(web.ActRevokeGrant), run: resource(false),
	})
}

func holdsGrant(ctx context.Context, g authz.Writer, t authz.Tuple) (bool, error) {
	ts, _, err := g.Tuples(ctx, authz.TupleQuery{Subject: t.Subject, Relation: t.Relation, Resource: t.Resource, Page: authz.Page{Limit: 1}})
	return len(ts) > 0, err
}

func (a *appAuth) mayShare(ctx context.Context, resType, resID string) (bool, error) {
	share := a.host.SharePermission
	if share == "" {
		return false, nil
	}
	err := can(ctx, app.PermRolesGrant, kernel.Resource{})
	if err == nil || fault.CodeOf(err) != fault.CodeDenied {
		return false, err
	}
	if resType == "" || resID == "" || resID == "*" {
		return false, fault.Errorf(fault.CodeDenied, "this call needs %s, or %s on the one resource it names", app.PermRolesGrant, share).With("permission", app.PermRolesGrant)
	}
	if err := kernel.Can(ctx, share, kernel.Resource{Type: resType, ID: resID}); err != nil {
		return false, err
	}
	return true, nil
}

func (a *appAuth) shareable(role string) bool {
	_, super := a.declaredRoles()
	return role != super && slices.Contains(a.host.ShareableRoles, role)
}

func (a *appAuth) registerTokenCommands() {
	own := kernel.Rule{Effect: kernel.EffectReadonly, Permission: app.PermTokensOwn}
	registerUserCommand(a, func() *pb.ListTokensRequest { return &pb.ListTokensRequest{} }, userCommand[*pb.ListTokensRequest]{
		name: "sys:auth:tokens:list", rule: own,
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListTokensRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			return a.tokensOf(ctx, p.ID, req.GetCursor(), req.GetLimit())
		},
	})
	registerUserCommand(a, func() *pb.ListUserTokensRequest { return &pb.ListUserTokensRequest{} }, userCommand[*pb.ListUserTokensRequest]{
		name: "sys:auth:users:tokens", rule: kernel.Rule{Effect: kernel.EffectReadonly}, admin: true,
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ListUserTokensRequest) (proto.Message, error) {
			if _, err := acc.Directory.Get(ctx, req.GetUserId()); err != nil {
				return nil, err
			}
			return a.tokensOf(ctx, req.GetUserId(), req.GetCursor(), req.GetLimit())
		},
	})
	registerUserCommand(a, func() *pb.CreateTokenRequest { return &pb.CreateTokenRequest{} }, userCommand[*pb.CreateTokenRequest]{
		name:   "sys:auth:tokens:create",
		rule:   kernel.Rule{Effect: kernel.EffectMutating, Permission: app.PermTokensOwn, Audit: true, MaxAge: a.lifetimes().OwnMaxAge, Agent: kernel.AgentDeny},
		target: selfOf[*pb.CreateTokenRequest],
		run: func(ctx context.Context, acc *web.Accounts, req *pb.CreateTokenRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			pats := a.web().pats
			if pats == nil || pats.Tokens == nil {
				return nil, fault.New(fault.CodeUnavailable, "this app keeps no access tokens; set SCORIX_WEB_LOCAL=1 with the sqlx module")
			}
			if req.GetName() == "" {
				return nil, fault.New(fault.CodeInvalid, "a token needs a name to tell it apart later")
			}
			abilities := req.GetAbilities()
			if len(abilities) == 0 {
				abilities = []string{"*"}
			}
			var expires time.Time
			if req.Expires != nil {
				if expires = req.GetExpires().AsTime(); !expires.After(time.Now()) {
					return nil, fault.New(fault.CodeInvalid, "the token would expire before it is used")
				}
			}
			if expires, err = a.tokenExpiry(expires); err != nil {
				return nil, err
			}
			text, t, err := pats.Issue(ctx, a.tokenPrefix(), p.ID, req.GetName(), abilities, expires)
			if err != nil {
				return nil, err
			}
			acc.NotifyChange(ctx, p.ID, web.ChangedToken)
			return &pb.CreateTokenResponse{Token: text, Info: tokenReply(t)}, nil
		},
	})
	registerUserCommand(a, func() *pb.TokenPolicyRequest { return &pb.TokenPolicyRequest{} }, userCommand[*pb.TokenPolicyRequest]{
		name: "sys:auth:tokens:policy", rule: own,
		run: func(context.Context, *web.Accounts, *pb.TokenPolicyRequest) (proto.Message, error) {
			return &pb.TokenPolicyResponse{MaxDays: int32(max(a.web().life.tokenMax, 0) / day)}, nil
		},
	})
	registerUserCommand(a, func() *pb.RevokeTokenRequest { return &pb.RevokeTokenRequest{} }, userCommand[*pb.RevokeTokenRequest]{
		name: "sys:auth:tokens:revoke",
		rule: kernel.Rule{Effect: kernel.EffectIdempotent, Permission: app.PermTokensOwn, Audit: true},
		target: func(ctx context.Context, r *pb.RevokeTokenRequest) (web.Action, web.Target, error) {
			p, err := personOf(ctx)
			return web.ActOwn, web.Target{Kind: web.TargetToken, ID: r.GetId(), Owner: p.ID}, err
		},
		run: func(ctx context.Context, _ *web.Accounts, req *pb.RevokeTokenRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			st := a.web().stores
			raw, err := hex.DecodeString(req.GetId())
			if err != nil || len(raw) != 32 || st.Tokens == nil {
				return nil, identity.ErrNoToken
			}
			hash := [32]byte(raw)
			t, err := st.Tokens.Token(ctx, hash)
			if err != nil {
				return nil, err
			}
			if t.UserID != p.ID {
				return nil, identity.ErrNoToken
			}
			if err := st.Tokens.DeleteToken(ctx, hash); err != nil {
				return nil, err
			}
			return &pb.RevokeTokenResponse{}, nil
		},
	})
}

func (a *appAuth) registerMFACommands() {
	rule := func(e kernel.Effect) kernel.Rule {
		return kernel.Rule{Effect: e, Audit: e != kernel.EffectReadonly, MaxAge: a.lifetimes().OwnMaxAge, Agent: kernel.AgentDeny}
	}
	registerUserCommand(a, func() *pb.MFAStatusRequest { return &pb.MFAStatusRequest{} }, userCommand[*pb.MFAStatusRequest]{
		name: "sys:auth:me:mfa:status", rule: kernel.Rule{Effect: kernel.EffectReadonly},
		run: func(ctx context.Context, _ *web.Accounts, _ *pb.MFAStatusRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			m, err := a.mfa()
			if err != nil {
				return nil, err
			}
			out := &pb.MFAStatusResponse{}
			f, err := m.Store.Factor(ctx, p.ID, identity.FactorTOTP)
			switch {
			case errors.Is(err, identity.ErrNoFactor):
				return out, nil
			case err != nil:
				return nil, err
			}
			out.Enrolled, out.Created = true, timestamppb.New(f.Created)
			codes, err := m.Store.RecoveryCodes(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			for _, c := range codes {
				if c.Used.IsZero() {
					out.RecoveryCodesLeft++
				}
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.EnrollMFARequest { return &pb.EnrollMFARequest{} }, userCommand[*pb.EnrollMFARequest]{
		name: "sys:auth:me:mfa:enroll", rule: rule(kernel.EffectMutating),
		target: selfOf[*pb.EnrollMFARequest],
		run: func(ctx context.Context, acc *web.Accounts, _ *pb.EnrollMFARequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			if _, err := a.mfa(); err != nil {
				return nil, err
			}
			u, err := acc.Directory.Get(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			if u.Kind == identity.Service {
				return nil, web.ErrServiceAccount
			}
			issuer := a.host.Title
			if issuer == "" {
				issuer = "scorix"
			}
			secret, uri, err := identity.EnrollTOTP(issuer, u)
			if err != nil {
				return nil, err
			}
			if err := a.web().login.KeepMFAEnrolment(ctx, p.ID, secret, time.Now().Add(a.lifetimes().TOTPEnrol)); errors.Is(err, identity.ErrPendingFull) {
				return nil, fault.New(fault.CodeOverloaded, "too many two-step enrolments are waiting; try again in a few minutes")
			} else if err != nil {
				return nil, err
			}
			return &pb.EnrollMFAResponse{Uri: uri, Secret: totp.Encode(secret)}, nil
		},
	})
	registerUserCommand(a, func() *pb.ConfirmMFARequest { return &pb.ConfirmMFARequest{} }, userCommand[*pb.ConfirmMFARequest]{
		name: "sys:auth:me:mfa:confirm", rule: rule(kernel.EffectMutating),
		target: selfOf[*pb.ConfirmMFARequest],
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ConfirmMFARequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			m, err := a.mfa()
			if err != nil {
				return nil, err
			}
			login := a.web().login
			secret, ok := login.MFAEnrolment(ctx, p.ID)
			if !ok {
				return nil, fault.New(fault.CodeInvalid, "no enrolment is pending; call sys:auth:me:mfa:enroll first")
			}
			if err := m.ConfirmTOTP(ctx, p.ID, secret, req.GetCode(), "authenticator"); err != nil {
				return nil, err
			}
			login.DropMFAEnrolment(ctx, p.ID)
			out, err := a.recoveryCodes(ctx, m, p.ID)
			if err != nil {
				return nil, err
			}
			return out, a.factorsChanged(ctx, acc, p.ID)
		},
	})
	registerUserCommand(a, func() *pb.DisableMFARequest { return &pb.DisableMFARequest{} }, userCommand[*pb.DisableMFARequest]{
		name: "sys:auth:me:mfa:disable", rule: rule(kernel.EffectDestructive),
		target: selfOf[*pb.DisableMFARequest],
		run: func(ctx context.Context, acc *web.Accounts, _ *pb.DisableMFARequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			m, err := a.mfa()
			if err != nil {
				return nil, err
			}
			if err := m.Store.DeleteFactors(ctx, p.ID); err != nil {
				return nil, err
			}
			return &pb.DisableMFAResponse{}, a.factorsChanged(ctx, acc, p.ID)
		},
	})
	registerUserCommand(a, func() *pb.NewRecoveryCodesRequest { return &pb.NewRecoveryCodesRequest{} }, userCommand[*pb.NewRecoveryCodesRequest]{
		name: "sys:auth:me:mfa:recoveryCodes", rule: rule(kernel.EffectMutating),
		target: selfOf[*pb.NewRecoveryCodesRequest],
		run: func(ctx context.Context, _ *web.Accounts, _ *pb.NewRecoveryCodesRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			m, err := a.mfa()
			if err != nil {
				return nil, err
			}
			if _, err := m.Store.Factor(ctx, p.ID, identity.FactorTOTP); err != nil {
				return nil, err
			}
			return a.recoveryCodes(ctx, m, p.ID)
		},
	})
}

func passkeyReply(p identity.Passkey) *pb.Passkey {
	out := &pb.Passkey{Id: base64.RawURLEncoding.EncodeToString(p.CredentialID), Label: p.Label, Created: timestamppb.New(p.Created)}
	if !p.LastUsed.IsZero() {
		out.LastUsed = timestamppb.New(p.LastUsed)
	}
	return out
}

func passkeyID(id string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(raw) == 0 {
		return nil, fault.New(fault.CodeInvalid, "id is not a passkey id from sys:auth:me:passkeys:list")
	}
	return raw, nil
}

func (a *appAuth) passkeyStore() (identity.PasskeyStore, error) {
	if l := a.web().login; l == nil || !l.Passkeys() {
		return nil, fault.New(fault.CodeUnavailable, web.ErrPasskeysOff.Error())
	}
	return a.web().stores.Passkeys, nil
}

func webSessionOf(ctx context.Context) (kernel.Principal, string, error) {
	p, err := personOf(ctx)
	if err != nil {
		return p, "", err
	}
	info, _ := kernel.AuthInfoFrom(ctx)
	if info.Session == "" {
		return p, "", fault.New(fault.CodeInvalid, "a passkey is registered from a signed-in web session")
	}
	return p, info.Session, nil
}

func passkeyFault(err error) error {
	switch {
	case errors.Is(err, identity.ErrNoPasskey):
		return fault.New(fault.CodeNotFound, err.Error())
	case errors.Is(err, web.ErrNoCeremony), errors.Is(err, identity.ErrPasskeyRefused), errors.Is(err, identity.ErrPasskeyTaken):
		return fault.New(fault.CodeInvalid, err.Error())
	}
	return err
}

func (a *appAuth) registerPasskeyCommands() {
	rule := func(e kernel.Effect) kernel.Rule {
		return kernel.Rule{Effect: e, Audit: true, MaxAge: a.lifetimes().OwnMaxAge, Agent: kernel.AgentDeny}
	}
	registerUserCommand(a, func() *pb.ListPasskeysRequest { return &pb.ListPasskeysRequest{} }, userCommand[*pb.ListPasskeysRequest]{
		name: "sys:auth:me:passkeys:list", rule: kernel.Rule{Effect: kernel.EffectReadonly},
		run: func(ctx context.Context, _ *web.Accounts, _ *pb.ListPasskeysRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			st, err := a.passkeyStore()
			if err != nil {
				return nil, err
			}
			list, err := st.List(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			out := &pb.ListPasskeysResponse{Passkeys: []*pb.Passkey{}}
			for _, k := range list {
				out.Passkeys = append(out.Passkeys, passkeyReply(k))
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.BeginPasskeyRequest { return &pb.BeginPasskeyRequest{} }, userCommand[*pb.BeginPasskeyRequest]{
		name: "sys:auth:me:passkeys:begin", rule: rule(kernel.EffectMutating),
		target: selfOf[*pb.BeginPasskeyRequest],
		run: func(ctx context.Context, _ *web.Accounts, _ *pb.BeginPasskeyRequest) (proto.Message, error) {
			p, handle, err := webSessionOf(ctx)
			if err != nil {
				return nil, err
			}
			if _, err := a.passkeyStore(); err != nil {
				return nil, err
			}
			raw, err := a.web().login.BeginPasskey(ctx, p.ID, handle)
			if err != nil {
				return nil, passkeyFault(err)
			}
			var creation struct {
				PublicKey json.RawMessage `json:"publicKey"`
			}
			options := &structpb.Struct{}
			if err := json.Unmarshal(raw, &creation); err != nil {
				return nil, err
			}
			if err := protojson.Unmarshal(creation.PublicKey, options); err != nil {
				return nil, err
			}
			return &pb.BeginPasskeyResponse{Options: options}, nil
		},
	})
	registerUserCommand(a, func() *pb.FinishPasskeyRequest { return &pb.FinishPasskeyRequest{} }, userCommand[*pb.FinishPasskeyRequest]{
		name: "sys:auth:me:passkeys:finish", rule: rule(kernel.EffectMutating),
		target: selfOf[*pb.FinishPasskeyRequest],
		run: func(ctx context.Context, _ *web.Accounts, req *pb.FinishPasskeyRequest) (proto.Message, error) {
			p, handle, err := webSessionOf(ctx)
			if err != nil {
				return nil, err
			}
			if _, err := a.passkeyStore(); err != nil {
				return nil, err
			}
			if req.GetCredential() == nil {
				return nil, fault.New(fault.CodeInvalid, "credential is the RegistrationResponseJSON from navigator.credentials.create")
			}
			response, err := protojson.Marshal(req.GetCredential())
			if err != nil {
				return nil, err
			}
			k, err := a.web().login.FinishPasskey(ctx, p.ID, handle, response, req.GetLabel())
			if err != nil {
				return nil, passkeyFault(err)
			}
			return passkeyReply(k), nil
		},
	})
	registerUserCommand(a, func() *pb.RenamePasskeyRequest { return &pb.RenamePasskeyRequest{} }, userCommand[*pb.RenamePasskeyRequest]{
		name: "sys:auth:me:passkeys:rename", rule: rule(kernel.EffectIdempotent),
		target: selfOf[*pb.RenamePasskeyRequest],
		run: func(ctx context.Context, _ *web.Accounts, req *pb.RenamePasskeyRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			st, err := a.passkeyStore()
			if err != nil {
				return nil, err
			}
			id, err := passkeyID(req.GetId())
			if err != nil {
				return nil, err
			}
			label := web.PasskeyLabel(req.GetLabel())
			if err := st.Rename(ctx, p.ID, id, label); err != nil {
				return nil, passkeyFault(err)
			}
			k, err := st.ByCredentialID(ctx, id)
			if err != nil {
				return nil, passkeyFault(err)
			}
			return passkeyReply(k), nil
		},
	})
	registerUserCommand(a, func() *pb.DeletePasskeyRequest { return &pb.DeletePasskeyRequest{} }, userCommand[*pb.DeletePasskeyRequest]{
		name: "sys:auth:me:passkeys:delete", rule: rule(kernel.EffectDestructive),
		target: selfOf[*pb.DeletePasskeyRequest],
		run: func(ctx context.Context, acc *web.Accounts, req *pb.DeletePasskeyRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			st, err := a.passkeyStore()
			if err != nil {
				return nil, err
			}
			id, err := passkeyID(req.GetId())
			if err != nil {
				return nil, err
			}
			gone, _ := st.ByCredentialID(ctx, id)
			if err := st.Delete(ctx, p.ID, id); err != nil {
				return nil, passkeyFault(err)
			}
			u, err := acc.Directory.Get(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			info, _ := kernel.AuthInfoFrom(ctx)
			if _, err := acc.PasskeysChanged(ctx, u, info.Session, web.PasskeyDeleted, gone); err != nil {
				return nil, err
			}
			return &pb.DeletePasskeyResponse{}, nil
		},
	})
}

func (a *appAuth) factorsChanged(ctx context.Context, acc *web.Accounts, userID string) error {
	u, err := acc.Directory.Get(ctx, userID)
	if err != nil {
		return err
	}
	info, _ := kernel.AuthInfoFrom(ctx)
	_, err = acc.FactorsChanged(ctx, u, info.Session)
	return err
}

func (a *appAuth) registerAuditCommands() {
	registerUserCommand(a, func() *pb.ListAuditRequest { return &pb.ListAuditRequest{} }, userCommand[*pb.ListAuditRequest]{
		name: "sys:auth:audit:list", rule: kernel.Rule{Effect: kernel.EffectReadonly, Permission: app.PermAuditRead},
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListAuditRequest) (proto.Message, error) {
			log, err := a.auditLog()
			if err != nil {
				return nil, err
			}
			page, next, err := log.List(ctx, auditQuery(req))
			if err != nil {
				return nil, err
			}
			out := &pb.ListAuditResponse{NextCursor: next, Entries: []*pb.AuditEntry{}}
			for _, r := range page {
				out.Entries = append(out.Entries, auditReply(r))
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.ListAuditRequest { return &pb.ListAuditRequest{} }, userCommand[*pb.ListAuditRequest]{
		name: "sys:auth:audit:export", rule: kernel.Rule{Effect: kernel.EffectReadonly, Permission: app.PermAuditRead, Audit: true, Agent: kernel.AgentDeny},
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListAuditRequest) (proto.Message, error) {
			log, err := a.auditLog()
			if err != nil {
				return nil, err
			}
			var b bytes.Buffer
			if err := log.Export(ctx, &b, auditQuery(req)); err != nil {
				return nil, err
			}
			return &pb.ExportAuditResponse{Jsonl: b.String()}, nil
		},
	})
	registerUserCommand(a, func() *pb.ExportUserRequest { return &pb.ExportUserRequest{} }, userCommand[*pb.ExportUserRequest]{
		name: "sys:auth:users:export", admin: true,
		rule: kernel.Rule{Effect: kernel.EffectReadonly, Audit: true, MaxAge: a.lifetimes().AdminMaxAge, Agent: kernel.AgentDeny},
		run:  a.exportUser,
	})
}

func (a *appAuth) exportUser(ctx context.Context, acc *web.Accounts, req *pb.ExportUserRequest) (proto.Message, error) {
	u, err := acc.Directory.Get(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	out := &pb.ExportUserResponse{}
	if out.User, err = userReply(ctx, acc, u); err != nil {
		return nil, err
	}
	w := a.web()
	st := w.stores
	if st.Teams != nil {
		teams, err := st.Teams.TeamsOf(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range teams {
			out.Teams = append(out.Teams, &pb.Team{Id: t.ID, Name: t.Name, Source: string(t.Source), Issuer: t.Issuer})
		}
	}
	if st.Bindings != nil {
		bs, err := st.Bindings.Bindings(ctx, identity.SubjectUser, u.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range bs {
			out.Bindings = append(out.Bindings, &pb.RoleBinding{SubjectKind: string(b.SubjectKind), SubjectId: b.SubjectID, Role: b.Role, ExpiresAt: expiresReply(b.Expires)})
		}
	}
	if w.grants != nil {
		q := authz.TupleQuery{Subject: authz.Entity{Type: string(identity.SubjectUser), ID: u.ID}, Page: authz.Page{Limit: 1000}}
		for {
			ts, next, err := w.grants.Tuples(ctx, q)
			if err != nil {
				return nil, err
			}
			for _, t := range ts {
				out.Grants = append(out.Grants, grantReply(t))
			}
			if next == "" {
				break
			}
			q.Page.Token = next
		}
	}
	if st.Tokens != nil {
		ts, err := st.Tokens.Tokens(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			out.Tokens = append(out.Tokens, tokenReply(t))
		}
	}
	if st.MFA != nil {
		fs, err := st.MFA.Factors(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		out.Mfa = len(fs) > 0
	}
	if w.auditLog != nil {
		q := identity.AuditQuery{ActorID: u.ID, Limit: maxPage}
		for {
			page, next, err := w.auditLog.List(ctx, q)
			if err != nil {
				return nil, err
			}
			for _, r := range page {
				out.Audit = append(out.Audit, auditReply(r))
			}
			if next == "" {
				break
			}
			q.Cursor = next
		}
	}
	return out, nil
}

func (a *appAuth) registerExplainCommand() {
	const name = "sys:auth:explain"
	a.RequestType(name, &pb.ExplainRequest{})
	a.Command(name, func(ctx context.Context, data json.RawMessage, _ app.ChunkStream) (any, error) {
		req := &pb.ExplainRequest{}
		if err := decodeRequest(data, req); err != nil {
			return nil, err
		}
		res, err := a.explain(ctx, req)
		if err != nil {
			return nil, err
		}
		return encodeReply(res)
	})
	a.Rule(name, kernel.Rule{Effect: kernel.EffectReadonly, Permission: app.PermRolesGrant})
}

func (a *appAuth) explain(ctx context.Context, req *pb.ExplainRequest) (*pb.ExplainResponse, error) {
	az := a.Authz()
	if az == nil {
		return nil, fault.New(fault.CodeUnavailable, "this app decides no permissions through authz, so there is nothing to explain")
	}
	kind, err := subjectOf(req.GetSubjectKind(), req.GetSubjectId())
	if err != nil {
		return nil, err
	}
	switch {
	case req.GetPermission() == "":
		return nil, fault.New(fault.CodeInvalid, "permission names what to explain")
	case (req.GetResourceType() == "") != (req.GetResourceId() == ""):
		return nil, fault.New(fault.CodeInvalid, "resource_type and resource_id name one resource together, or are both empty")
	}
	subject, err := az.Subject(identity.WithGroups(ctx, nil), kernel.Principal{Kind: kernel.Kind(kind), ID: req.GetSubjectId()})
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	d := az.Explain(ctx, authz.Request{Subject: subject, Action: req.GetPermission(),
		Resource: authz.Entity{Type: req.GetResourceType(), ID: req.GetResourceId()}})
	out := &pb.ExplainResponse{Allow: d.Allow, Reason: d.Reason, ReasonCode: d.Code, ReasonParams: d.Params}
	if len(d.Context) > 0 {
		raw, err := json.Marshal(d.Context)
		if err != nil {
			return nil, err
		}
		out.Context = &structpb.Struct{}
		if err := protojson.Unmarshal(raw, out.Context); err != nil {
			return nil, err
		}
	}
	return out, nil
}
