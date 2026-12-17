package auth

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tradalab/scorix/app"
	pb "github.com/tradalab/scorix/auth/authpb"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

const (
	reasonAdmin = "admin"
)

// The "reason" detail of a failed_precondition fault, so a page can word the refusal.
const (
	// ReasonLastAdmin is a change that would leave no enabled administrator (ErrLastAdmin).
	ReasonLastAdmin = "last_admin"
	// ReasonSelf is a caller disabling, expiring or deleting their own account (ErrSelf).
	ReasonSelf = "self"
)

var (
	// ErrLastAdmin refuses a change that would leave no enabled administrator.
	ErrLastAdmin = web.ErrLastAdmin
	// ErrSelf refuses disabling or deleting the caller's own account.
	ErrSelf = web.ErrSelf
	// ErrSelfExpiry refuses an expiry on the caller's own account; errors.Is matches it to ErrSelf.
	ErrSelfExpiry = web.ErrSelfExpiry
	// ErrIdPPassword refuses a local password for an account that signs in through its IdP.
	ErrIdPPassword = web.ErrIdPPassword
	// ErrServiceAccount refuses a password, sign-in source, second factor or passkey for a service account.
	ErrServiceAccount = web.ErrServiceAccount
	// ErrProfileManaged refuses a profile change for an account whose IdP owns the profile.
	ErrProfileManaged = web.ErrProfileManaged
	// ErrNoBindings is returned when the identity store keeps no role bindings.
	ErrNoBindings = web.ErrNoBindings
	// ErrNoDirectory is returned when the app keeps no user accounts.
	ErrNoDirectory = web.ErrNoDirectory
)

func (a *appAuth) accounts() (*web.Accounts, error) {
	w := a.web()
	if w.login == nil || w.dir == nil {
		return nil, fault.New(fault.CodeUnavailable, "this app keeps no users; set SCORIX_WEB_LOCAL=1 with the sqlx module")
	}
	return w.login.Accounts(), nil
}

func decodeRequest(data json.RawMessage, into proto.Message) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(data, into); err != nil {
		return fault.Errorf(fault.CodeInvalid, "the request does not fit %s: %v", into.ProtoReflect().Descriptor().Name(), err)
	}
	return nil
}

func encodeReply(m proto.Message) (any, error) {
	b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(m)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func userReply(ctx context.Context, acc *web.Accounts, u identity.User) (*pb.AuthUser, error) {
	out, err := userReplies(ctx, acc, []identity.User{u})
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

func userReplies(ctx context.Context, acc *web.Accounts, users []identity.User) ([]*pb.AuthUser, error) {
	ids := make([]string, 0, len(users))
	for _, u := range users {
		ids = append(ids, u.ID)
	}
	var (
		withTOTP map[string]bool
		passkeys map[string]int
		err      error
	)
	if m := acc.Stores.MFA; m != nil {
		if withTOTP, err = m.WithTOTP(ctx, ids); err != nil {
			return nil, err
		}
	}
	if p := acc.Stores.Passkeys; p != nil {
		if passkeys, err = p.Count(ctx, ids); err != nil {
			return nil, err
		}
	}
	owners, err := ownerLogins(ctx, acc, users)
	if err != nil {
		return nil, err
	}
	out := make([]*pb.AuthUser, 0, len(users))
	for _, u := range users {
		r, err := userBase(ctx, acc, u)
		if err != nil {
			return nil, err
		}
		r.Mfa, r.Passkeys = withTOTP[u.ID], int32(passkeys[u.ID])
		r.OwnerId, r.OwnerLogin = u.Owner, owners[u.Owner]
		out = append(out, r)
	}
	return out, nil
}

func ownerLogins(ctx context.Context, acc *web.Accounts, users []identity.User) (map[string]string, error) {
	out := map[string]string{}
	for _, u := range users {
		if u.Owner == "" {
			continue
		}
		if _, seen := out[u.Owner]; seen {
			continue
		}
		owner, err := acc.Directory.Get(ctx, u.Owner)
		switch {
		case errors.Is(err, identity.ErrNoUser):
			out[u.Owner] = ""
		case err != nil:
			return nil, err
		default:
			out[u.Owner] = owner.Login
		}
	}
	return out, nil
}

func userBase(ctx context.Context, acc *web.Accounts, u identity.User) (*pb.AuthUser, error) {
	roles, err := acc.Roles(ctx, u)
	if err != nil {
		return nil, err
	}
	out := &pb.AuthUser{
		Id: u.ID, Login: u.Login, Name: u.Name, Email: u.Email, Kind: string(u.Kind), Disabled: u.Disabled,
		MustChange: u.MustChange, Source: u.Source, Roles: roles,
		Created: timestamppb.New(u.Created), Updated: timestamppb.New(u.Updated),
		EmailVerified: u.EmailVerified, Locale: u.Locale, Zoneinfo: u.ZoneInfo, Pending: u.Pending,
	}
	if !u.LastSignIn.IsZero() {
		out.LastSignIn = timestamppb.New(u.LastSignIn)
	}
	if u.ExpiresAt != nil {
		out.ExpiresAt = timestamppb.New(*u.ExpiresAt)
	}
	return out, nil
}

func accountFault(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, identity.ErrNoUser):
		return fault.New(fault.CodeNotFound, "no such user")
	case errors.Is(err, identity.ErrSignInFailed):
		return fault.New(fault.CodeDenied, "the current password is wrong")
	case errors.Is(err, identity.ErrBadCursor), errors.Is(err, identity.ErrLoginTaken), errors.Is(err, identity.ErrSourceTaken),
		errors.Is(err, password.ErrTooShort), errors.Is(err, password.ErrTooLong),
		errors.Is(err, password.ErrCommon), errors.Is(err, password.ErrPersonal), errors.Is(err, password.ErrBreached),
		errors.Is(err, identity.ErrBadLocale), errors.Is(err, identity.ErrBadZone), errors.Is(err, identity.ErrBadText), errors.Is(err, web.ErrProfileManaged):
		return fault.New(fault.CodeInvalid, err.Error())
	case errors.Is(err, identity.ErrNoTeam), errors.Is(err, identity.ErrNoToken), errors.Is(err, identity.ErrNoFactor):
		return fault.New(fault.CodeNotFound, err.Error())
	case errors.Is(err, identity.ErrTeamTaken), errors.Is(err, identity.ErrMFAFailed):
		return fault.New(fault.CodeInvalid, err.Error())
	case errors.Is(err, identity.ErrNoSeal):
		return fault.New(fault.CodeUnavailable, err.Error())
	case errors.Is(err, web.ErrLastAdmin):
		return fault.New(fault.CodeFailedPrecondition, err.Error()).With("reason", ReasonLastAdmin)
	case errors.Is(err, web.ErrSelf):
		return fault.New(fault.CodeFailedPrecondition, err.Error()).With("reason", ReasonSelf)
	case errors.Is(err, web.ErrIdPPassword), errors.Is(err, web.ErrServiceAccount), errors.Is(err, web.ErrNoAdminRole):
		return fault.New(fault.CodeFailedPrecondition, err.Error())
	case errors.Is(err, web.ErrNoTarget):
		return fault.New(fault.CodeInvalid, err.Error())
	case errors.Is(err, web.ErrNotYours):
		return fault.New(fault.CodeDenied, err.Error())
	case errors.Is(err, web.ErrNoTeams):
		return fault.New(fault.CodeUnavailable, err.Error())
	case errors.Is(err, identity.ErrNoInvite), errors.Is(err, identity.ErrNoTombstone):
		return fault.New(fault.CodeNotFound, err.Error())
	}
	if th, ok := errors.AsType[*identity.ThrottledError](err); ok {
		return fault.New(fault.CodeOverloaded, th.Error()).With("retry_after", int64(th.Wait.Seconds()+1))
	}
	return err
}

type userCommand[Req proto.Message] struct {
	name   string
	rule   kernel.Rule
	admin  bool
	target func(ctx context.Context, req Req) (web.Action, web.Target, error)
	run    func(ctx context.Context, acc *web.Accounts, req Req) (proto.Message, error)
}

func (a *appAuth) declareTarget(name string) {
	if a.targets == nil {
		a.targets = map[string]bool{}
	}
	a.targets[name] = true
}

func self(ctx context.Context) (web.Action, web.Target, error) {
	p, err := personOf(ctx)
	return web.ActOwn, web.UserTarget(p.ID), err
}

func selfOf[Req proto.Message](ctx context.Context, _ Req) (web.Action, web.Target, error) {
	return self(ctx)
}

func on[Req proto.Message](act web.Action, target func(Req) web.Target) func(context.Context, Req) (web.Action, web.Target, error) {
	return func(_ context.Context, req Req) (web.Action, web.Target, error) { return act, target(req), nil }
}

func registerUserCommand[Req proto.Message](a *appAuth, newReq func() Req, c userCommand[Req]) {
	if c.admin {
		c.rule.Permission = app.PermUsersManage
	}
	if c.rule.Effect != kernel.EffectReadonly {
		if c.target == nil {
			panic("scorix auth: the mutating command " + c.name + " declares no target")
		}
		a.declareTarget(c.name)
		a.declareAuditTarget(c.name, auditTargetFrom(newReq, c.target))
	}
	a.RequestType(c.name, newReq())
	a.Command(c.name, func(ctx context.Context, data json.RawMessage, _ app.ChunkStream) (any, error) {
		acc, err := a.accounts()
		if err != nil {
			return nil, err
		}
		req := newReq()
		if err := decodeRequest(data, req); err != nil {
			return nil, err
		}
		if c.target != nil {
			act, t, err := c.target(ctx, req)
			if err != nil {
				return nil, accountFault(err)
			}
			if log := a.web().auditLog; log != nil && t.Kind == web.TargetUser && !act.Creates() {
				log.Note(ctx, t.ID)
			}
			if ctx, err = acc.Authorize(ctx, act, t); err != nil {
				return nil, accountFault(err)
			}
		}
		res, err := c.run(ctx, acc, req)
		if err != nil {
			return nil, accountFault(err)
		}
		return encodeReply(res)
	})
	a.Rule(c.name, c.rule)
}

func (a *appAuth) registerUserCommands() {
	read := kernel.Rule{Effect: kernel.EffectReadonly}
	write := func(e kernel.Effect) kernel.Rule {
		return kernel.Rule{Effect: e, Audit: true, MaxAge: a.lifetimes().AdminMaxAge, Agent: kernel.AgentDeny}
	}
	registerUserCommand(a, func() *pb.ListUsersRequest { return &pb.ListUsersRequest{} }, userCommand[*pb.ListUsersRequest]{
		name: "sys:auth:users:list", rule: read, admin: true,
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ListUsersRequest) (proto.Message, error) {
			list, next, err := acc.Directory.List(ctx, identity.UserQuery{Prefix: req.GetPrefix(), Disabled: req.Disabled, Cursor: req.GetCursor(), Limit: int(req.GetLimit())})
			if err != nil {
				return nil, err
			}
			users, err := userReplies(ctx, acc, list)
			if err != nil {
				return nil, err
			}
			return &pb.ListUsersResponse{NextCursor: next, Users: users}, nil
		},
	})
	registerUserCommand(a, func() *pb.GetUserRequest { return &pb.GetUserRequest{} }, userCommand[*pb.GetUserRequest]{
		name: "sys:auth:users:get", rule: read, admin: true,
		run: func(ctx context.Context, acc *web.Accounts, req *pb.GetUserRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetId(), req.GetLogin())
			if err != nil {
				return nil, err
			}
			return userReply(ctx, acc, u)
		},
	})
	registerUserCommand(a, func() *pb.InviteUserRequest { return &pb.InviteUserRequest{} }, userCommand[*pb.InviteUserRequest]{
		name: "sys:auth:users:invite", rule: write(kernel.EffectMutating), admin: true,
		target: on(web.ActInvite, func(r *pb.InviteUserRequest) web.Target {
			return web.Target{Kind: web.TargetInvite, ID: r.GetLogin(), Roles: r.GetRoles()}
		}),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.InviteUserRequest) (proto.Message, error) {
			if err := a.checkRoles(req.GetRoles(), nil); err != nil {
				return nil, err
			}
			token, expires, err := acc.Invite(ctx, req.GetLogin(), req.GetRoles())
			if err != nil {
				return nil, err
			}
			return &pb.InviteUserResponse{Link: a.pagePath("/invite#") + token, Expires: timestamppb.New(expires)}, nil
		},
	})
	registerUserCommand(a, func() *pb.CreateUserRequest { return &pb.CreateUserRequest{} }, userCommand[*pb.CreateUserRequest]{
		name: "sys:auth:users:create", rule: write(kernel.EffectMutating), admin: true,
		target: on(web.ActCreateUser, func(r *pb.CreateUserRequest) web.Target {
			return web.Target{Kind: web.TargetUser, ID: r.GetLogin(), Roles: r.GetRoles()}
		}),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.CreateUserRequest) (proto.Message, error) {
			kind := identity.Kind(req.GetKind())
			switch {
			case kind == identity.Service && req.GetPassword() != "":
				return nil, fault.New(fault.CodeInvalid, "a service account has no password; it signs in only with access tokens")
			case kind == identity.Service:
			case kind != "" && kind != identity.Person:
				return nil, fault.Errorf(fault.CodeInvalid, "kind %q is neither person nor service", kind)
			case req.GetPassword() == "":
				return nil, fault.New(fault.CodeInvalid, "a local user needs a password; send an invite to let them choose one")
			}
			nu := identity.User{Login: req.GetLogin(), Name: req.GetName(), Email: req.GetEmail(), Kind: kind, MustChange: req.GetMustChange() && kind != identity.Service}
			if req.ExpiresAt != nil {
				at := req.GetExpiresAt().AsTime()
				nu.ExpiresAt = &at
			}
			if err := a.checkRoles(req.GetRoles(), nil); err != nil {
				return nil, err
			}
			u, err := acc.Create(ctx, nu, req.GetPassword(), req.GetRoles())
			if err != nil {
				return nil, err
			}
			return userReply(ctx, acc, u)
		},
	})
	registerUserCommand(a, func() *pb.UpdateUserRequest { return &pb.UpdateUserRequest{} }, userCommand[*pb.UpdateUserRequest]{
		name: "sys:auth:users:update", rule: write(kernel.EffectIdempotent), admin: true,
		target: on(web.ActUpdateUser, func(r *pb.UpdateUserRequest) web.Target {
			return web.Target{Kind: web.TargetUser, ID: r.GetId(), Roles: r.GetRoles().GetRoles(), RolesSet: r.Roles != nil}
		}),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.UpdateUserRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetId(), "")
			if err != nil {
				return nil, err
			}
			change := web.UserChange{Login: req.Login, Name: req.Name, Email: req.Email, MustChange: req.MustChange}
			switch {
			case req.GetNoExpiry() && req.ExpiresAt != nil:
				return nil, fault.New(fault.CodeInvalid, "send expiresAt or noExpiry, not both")
			case req.GetNoExpiry():
				change.ExpiresAt = &time.Time{}
			case req.ExpiresAt != nil:
				at := req.GetExpiresAt().AsTime()
				change.ExpiresAt = &at
			}
			if req.Roles != nil {
				roles := req.GetRoles().GetRoles()
				held, err := acc.Roles(ctx, u)
				if err != nil {
					return nil, err
				}
				if err := a.checkRoles(roles, held); err != nil {
					return nil, err
				}
				change.Roles = &roles
			}
			if u, err = acc.Update(ctx, u.ID, change); err != nil {
				return nil, err
			}
			return userReply(ctx, acc, u)
		},
	})
	registerUserCommand(a, func() *pb.DisableUserRequest { return &pb.DisableUserRequest{} }, userCommand[*pb.DisableUserRequest]{
		name: "sys:auth:users:disable", rule: write(kernel.EffectIdempotent), admin: true,
		target: func(_ context.Context, r *pb.DisableUserRequest) (web.Action, web.Target, error) {
			if r.Disabled == nil || r.GetDisabled() {
				return web.ActDisableUser, web.UserTarget(r.GetId()), nil
			}
			return web.ActEnableUser, web.UserTarget(r.GetId()), nil
		},
		run: func(ctx context.Context, acc *web.Accounts, req *pb.DisableUserRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetId(), "")
			if err != nil {
				return nil, err
			}
			disabled := req.Disabled == nil || req.GetDisabled()
			if u, err = acc.Update(ctx, u.ID, web.UserChange{Disabled: &disabled}); err != nil {
				return nil, err
			}
			return userReply(ctx, acc, u)
		},
	})
	registerUserCommand(a, func() *pb.DeleteUserRequest { return &pb.DeleteUserRequest{} }, userCommand[*pb.DeleteUserRequest]{
		name: "sys:auth:users:delete", rule: write(kernel.EffectDestructive), admin: true,
		target: on(web.ActDeleteUser, func(r *pb.DeleteUserRequest) web.Target { return web.UserTarget(r.GetId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.DeleteUserRequest) (proto.Message, error) {
			if err := acc.Delete(ctx, req.GetId()); err != nil {
				return nil, err
			}
			return &pb.DeleteUserResponse{}, nil
		},
	})
	registerUserCommand(a, func() *pb.ResetPasswordRequest { return &pb.ResetPasswordRequest{} }, userCommand[*pb.ResetPasswordRequest]{
		name: "sys:auth:users:resetPassword", rule: write(kernel.EffectMutating), admin: true,
		target: on(web.ActSetPassword, func(r *pb.ResetPasswordRequest) web.Target { return web.UserTarget(r.GetId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ResetPasswordRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetId(), "")
			if err != nil {
				return nil, err
			}
			pw, out := req.GetPassword(), &pb.ResetPasswordResponse{}
			if pw == "" {
				if pw, err = web.TemporaryPassword(); err != nil {
					return nil, err
				}
				out.Password = pw
			}
			if _, err := acc.SetPassword(ctx, u, pw, true, ""); err != nil {
				return nil, err
			}
			if !req.GetKeepTokens() {
				n, err := acc.RevokeTokens(ctx, u, reasonAdmin)
				if err != nil {
					return nil, err
				}
				out.RevokedTokens = int32(n)
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.LinkUserRequest { return &pb.LinkUserRequest{} }, userCommand[*pb.LinkUserRequest]{
		name: "sys:auth:users:link", rule: write(kernel.EffectIdempotent), admin: true,
		target: func(_ context.Context, r *pb.LinkUserRequest) (web.Action, web.Target, error) {
			if r.GetUnlink() {
				return web.ActUnlink, web.UserTarget(r.GetId()), nil
			}
			return web.ActLink, web.UserTarget(r.GetId()), nil
		},
		run: func(ctx context.Context, acc *web.Accounts, req *pb.LinkUserRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetId(), "")
			if err != nil {
				return nil, err
			}
			if req.GetSource() == "" || req.GetSubject() == "" {
				return nil, fault.New(fault.CodeInvalid, `sys:auth:users:link takes {"id", "source": "oidc:<issuer>", "subject"}`)
			}
			if err := acc.Link(ctx, u, req.GetSource(), req.GetSubject(), req.GetUnlink()); err != nil {
				return nil, err
			}
			return userReply(ctx, acc, u)
		},
	})
	a.registerUserSessionCommands(read, write)
	a.registerLifecycleCommands(read, write)
	registerUserCommand(a, func() *pb.ChangeMyPasswordRequest { return &pb.ChangeMyPasswordRequest{} }, userCommand[*pb.ChangeMyPasswordRequest]{
		name: "sys:auth:me:password",
		rule: kernel.Rule{Effect: kernel.EffectMutating, Audit: true, MaxAge: a.lifetimes().OwnMaxAge, Agent: kernel.AgentDeny},
		target: func(ctx context.Context, _ *pb.ChangeMyPasswordRequest) (web.Action, web.Target, error) {
			p, _ := kernel.PrincipalFrom(ctx)
			info, _ := kernel.AuthInfoFrom(ctx)
			if p.Kind != kernel.User || info.Session == "" {
				return "", web.Target{}, fault.New(fault.CodeInvalid, "only a person signed in with a web session changes their password here")
			}
			return web.ActOwn, web.UserTarget(p.ID), nil
		},
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ChangeMyPasswordRequest) (proto.Message, error) {
			p, _ := kernel.PrincipalFrom(ctx)
			info, _ := kernel.AuthInfoFrom(ctx)
			if err := acc.ChangePassword(ctx, p.ID, req.GetCurrent(), req.GetPassword(), info.Session); err != nil {
				return nil, err
			}
			return &pb.ChangeMyPasswordResponse{}, nil
		},
	})
}

func userOf(ctx context.Context, acc *web.Accounts, id, login string) (identity.User, error) {
	switch {
	case id != "":
		return acc.Directory.Get(ctx, id)
	case login != "":
		return acc.Directory.ByLogin(ctx, login)
	}
	return identity.User{}, fault.New(fault.CodeInvalid, "name the user by id or login")
}

func sessionReply(s identity.Session, current string) *pb.WebSession {
	return &pb.WebSession{
		Handle: s.Handle(), Created: timestamppb.New(s.Created), Seen: timestamppb.New(s.Seen), Expires: timestamppb.New(s.Expires),
		Ip: s.IP, UserAgent: s.UserAgent, Current: current != "" && s.Handle() == current,
	}
}

func (a *appAuth) sessionsOfUser(ctx context.Context, acc *web.Accounts, userID string) (*identity.Sessions, kernel.Principal, error) {
	sessions := a.web().sessions
	if sessions == nil {
		return nil, kernel.Principal{}, fault.New(fault.CodeUnavailable, "this app keeps no web sessions; it is not serving web mode")
	}
	if userID == "" {
		return nil, kernel.Principal{}, fault.New(fault.CodeInvalid, "name the user by user_id")
	}
	u, err := acc.Directory.Get(ctx, userID)
	if err != nil {
		return nil, kernel.Principal{}, err
	}
	return sessions, kernel.Principal{Kind: kernel.User, ID: u.ID}, nil
}

func (a *appAuth) registerUserSessionCommands(read kernel.Rule, write func(kernel.Effect) kernel.Rule) {
	registerUserCommand(a, func() *pb.ListUserSessionsRequest { return &pb.ListUserSessionsRequest{} }, userCommand[*pb.ListUserSessionsRequest]{
		name: "sys:auth:users:sessions", rule: withPermission(read, app.PermSessionsRevoke),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ListUserSessionsRequest) (proto.Message, error) {
			sessions, p, err := a.sessionsOfUser(ctx, acc, req.GetUserId())
			if err != nil {
				return nil, err
			}
			live, err := sessions.Of(ctx, p)
			if err != nil {
				return nil, err
			}
			info, _ := kernel.AuthInfoFrom(ctx)
			out := &pb.ListUserSessionsResponse{Sessions: []*pb.WebSession{}}
			for _, s := range live {
				out.Sessions = append(out.Sessions, sessionReply(s, info.Session))
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.RevokeUserSessionsRequest { return &pb.RevokeUserSessionsRequest{} }, userCommand[*pb.RevokeUserSessionsRequest]{
		name: "sys:auth:users:revokeSessions", rule: withPermission(write(kernel.EffectIdempotent), app.PermSessionsRevoke),
		target: on(web.ActRevokeSessions, func(r *pb.RevokeUserSessionsRequest) web.Target { return web.UserTarget(r.GetUserId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.RevokeUserSessionsRequest) (proto.Message, error) {
			sessions, p, err := a.sessionsOfUser(ctx, acc, req.GetUserId())
			if err != nil {
				return nil, err
			}
			handle, ended := req.GetHandle(), 0
			if handle == "" {
				if ended, err = sessions.EndSubject(ctx, p); err != nil {
					return nil, err
				}
			} else {
				one, err := sessions.End(ctx, p, handle)
				if err != nil {
					return nil, err
				}
				if !one {
					return nil, fault.Errorf(fault.CodeNotFound, "user %s has no live session %s", p.ID, handle)
				}
				ended = 1
			}
			if ended > 0 {
				a.emitEvent(ctx, identity.EventSessionRevoked, p, map[string]any{"session": handle, "ended": ended, "reason": "admin"})
			}
			return &pb.RevokeUserSessionsResponse{Ended: int32(ended)}, nil
		},
	})
}
