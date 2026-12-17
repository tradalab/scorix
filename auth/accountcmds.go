package auth

import (
	"context"
	"encoding/hex"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/tradalab/scorix/auth/authpb"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func hashOf(id string, unknown error) ([32]byte, error) {
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != 32 {
		return [32]byte{}, unknown
	}
	return [32]byte(raw), nil
}

func (a *appAuth) issueToken(ctx context.Context, userID, name string, abilities []string, ts *timestamppb.Timestamp) (*pb.CreateTokenResponse, error) {
	pats := a.web().pats
	if pats == nil || pats.Tokens == nil {
		return nil, fault.New(fault.CodeUnavailable, "this app keeps no access tokens; set SCORIX_WEB_LOCAL=1 with the sqlx module")
	}
	if name == "" {
		return nil, fault.New(fault.CodeInvalid, "a token needs a name to tell it apart later")
	}
	if len(abilities) == 0 {
		abilities = []string{"*"}
	}
	var expires time.Time
	if ts != nil {
		if expires = ts.AsTime(); !expires.After(time.Now()) {
			return nil, fault.New(fault.CodeInvalid, "the token would expire before it is used")
		}
	}
	expires, err := a.tokenExpiry(expires)
	if err != nil {
		return nil, err
	}
	text, t, err := pats.Issue(ctx, a.tokenPrefix(), userID, name, abilities, expires)
	if err != nil {
		return nil, err
	}
	return &pb.CreateTokenResponse{Token: text, Info: tokenReply(t)}, nil
}

func (a *appAuth) registerReviewCommands(write func(kernel.Effect) kernel.Rule) {
	read := kernel.Rule{Effect: kernel.EffectReadonly}
	registerUserCommand(a, func() *pb.RevokeUserTokensRequest { return &pb.RevokeUserTokensRequest{} }, userCommand[*pb.RevokeUserTokensRequest]{
		name: "sys:auth:users:tokens:revoke", rule: write(kernel.EffectIdempotent), admin: true,
		target: on(web.ActRevokeTokens, func(r *pb.RevokeUserTokensRequest) web.Target { return web.UserTarget(r.GetUserId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.RevokeUserTokensRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetUserId(), "")
			if err != nil {
				return nil, err
			}
			switch {
			case req.GetAll() && req.GetTokenId() != "":
				return nil, fault.New(fault.CodeInvalid, "send tokenId or all, not both")
			case req.GetAll():
				n, err := acc.RevokeTokens(ctx, u, reasonAdmin)
				if err != nil {
					return nil, err
				}
				return &pb.RevokeUserTokensResponse{Revoked: int32(n)}, nil
			case req.GetTokenId() == "":
				return nil, fault.New(fault.CodeInvalid, "name the token by tokenId, or send all")
			}
			hash, err := hashOf(req.GetTokenId(), identity.ErrNoToken)
			if err != nil {
				return nil, err
			}
			if err := acc.RevokeToken(ctx, u, hash, reasonAdmin); err != nil {
				return nil, err
			}
			return &pb.RevokeUserTokensResponse{Revoked: 1}, nil
		},
	})
	registerUserCommand(a, func() *pb.CreateUserTokenRequest { return &pb.CreateUserTokenRequest{} }, userCommand[*pb.CreateUserTokenRequest]{
		name: "sys:auth:users:tokens:create", rule: write(kernel.EffectMutating), admin: true,
		target: on(web.ActIssueToken, func(r *pb.CreateUserTokenRequest) web.Target { return web.UserTarget(r.GetUserId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.CreateUserTokenRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetUserId(), "")
			if err != nil {
				return nil, err
			}
			if u.Kind != identity.Service {
				return nil, fault.New(fault.CodeFailedPrecondition, "an administrator issues tokens only to service accounts; a person makes their own with sys:auth:tokens:create")
			}
			return a.issueToken(ctx, u.ID, req.GetName(), req.GetAbilities(), req.GetExpires())
		},
	})
	registerUserCommand(a, func() *pb.ListBlockedSignInsRequest { return &pb.ListBlockedSignInsRequest{} }, userCommand[*pb.ListBlockedSignInsRequest]{
		name: "sys:auth:users:blocked", rule: read, admin: true,
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ListBlockedSignInsRequest) (proto.Message, error) {
			all, err := acc.Directory.Tombstones(ctx)
			if err != nil {
				return nil, err
			}
			page, next, err := pageOf(all, func(t identity.Tombstone) string { return t.Source + "\x00" + t.Subject }, req.GetCursor(), req.GetLimit())
			if err != nil {
				return nil, err
			}
			out := &pb.ListBlockedSignInsResponse{NextCursor: next, Blocked: []*pb.BlockedSignIn{}}
			for _, t := range page {
				out.Blocked = append(out.Blocked, &pb.BlockedSignIn{Source: t.Source, Subject: t.Subject, UserId: t.UserID, Login: t.Login, Deleted: timestamppb.New(t.Deleted)})
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.UnblockSignInRequest { return &pb.UnblockSignInRequest{} }, userCommand[*pb.UnblockSignInRequest]{
		name: "sys:auth:users:unblock", rule: write(kernel.EffectIdempotent), admin: true,
		target: func(_ context.Context, r *pb.UnblockSignInRequest) (web.Action, web.Target, error) {
			if r.GetSource() == "" || r.GetSubject() == "" {
				return "", web.Target{}, fault.New(fault.CodeInvalid, `sys:auth:users:unblock takes {"source": "oidc:<issuer>", "subject"}`)
			}
			return web.ActUnblock, web.Target{Kind: web.TargetBlocked, ID: r.GetSubject(), Source: r.GetSource()}, nil
		},
		run: func(ctx context.Context, acc *web.Accounts, req *pb.UnblockSignInRequest) (proto.Message, error) {
			if err := acc.Unblock(ctx, req.GetSource(), req.GetSubject()); err != nil {
				return nil, err
			}
			return &pb.UnblockSignInResponse{}, nil
		},
	})
	registerUserCommand(a, func() *pb.ListInvitesRequest { return &pb.ListInvitesRequest{} }, userCommand[*pb.ListInvitesRequest]{
		name: "sys:auth:invites:list", rule: read, admin: true,
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ListInvitesRequest) (proto.Message, error) {
			all, err := acc.Directory.Invites(ctx, time.Now())
			if err != nil {
				return nil, err
			}
			page, next, err := pageOf(all, func(inv identity.Invite) string { return hex.EncodeToString(inv.TokenHash[:]) }, req.GetCursor(), req.GetLimit())
			if err != nil {
				return nil, err
			}
			out := &pb.ListInvitesResponse{NextCursor: next, Invites: []*pb.PendingInvite{}}
			for _, inv := range page {
				out.Invites = append(out.Invites, &pb.PendingInvite{Id: hex.EncodeToString(inv.TokenHash[:]), Login: inv.Login, Roles: inv.Roles, Expires: timestamppb.New(inv.Expires)})
			}
			return out, nil
		},
	})
	registerUserCommand(a, func() *pb.RevokeInviteRequest { return &pb.RevokeInviteRequest{} }, userCommand[*pb.RevokeInviteRequest]{
		name: "sys:auth:invites:revoke", rule: write(kernel.EffectDestructive), admin: true,
		target: on(web.ActRevokeInvite, func(r *pb.RevokeInviteRequest) web.Target { return web.Target{Kind: web.TargetInvite, ID: r.GetId()} }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.RevokeInviteRequest) (proto.Message, error) {
			if err := acc.RevokeInvite(ctx, req.GetId()); err != nil {
				return nil, err
			}
			return &pb.RevokeInviteResponse{}, nil
		},
	})
}
