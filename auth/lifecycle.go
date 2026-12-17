package auth

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/tradalab/scorix/auth/authpb"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
)

const (
	disableInactiveEvery = 24 * time.Hour
	day                  = 24 * time.Hour
)

type lifecycleEnv struct {
	dormant   time.Duration
	tokenMax  time.Duration
	idpMaxAge time.Duration
	breaches  password.Breaches
}

func wholeDays(getenv func(string) string, name string) (time.Duration, error) {
	v := getenv(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("scorix: %s is %q; set a whole number of days, 0 for off", name, v)
	}
	return time.Duration(n) * day, nil
}

func lifecycleOf(c WebAuth) lifecycleEnv {
	out := lifecycleEnv{dormant: c.DormantAfter, tokenMax: c.TokenMaxAge, idpMaxAge: c.OIDCMaxAge}
	if c.BreachCheck {
		out.breaches = password.HIBP{}
	}
	return out
}

func (a *appAuth) disableInactive(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		w := a.web()
		if w.login != nil && w.dir != nil {
			a.runOnOneReplica(ctx, "disable-inactive", every, func() {
				n, err := w.login.Accounts().DisableInactive(ctx, w.life.dormant)
				switch {
				case err != nil && ctx.Err() == nil:
					logger.Warn("scorix: disabling expired and dormant accounts failed", "error", err)
				case n > 0:
					logger.Info("scorix: disabled expired or dormant accounts", "count", n)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func profileReply(u identity.User) *pb.AuthProfile {
	return &pb.AuthProfile{Id: u.ID, Login: u.Login, Name: u.Name, Email: u.Email, EmailVerified: u.EmailVerified,
		Locale: u.Locale, Zoneinfo: u.ZoneInfo, Source: u.Source, Managed: strings.HasPrefix(u.Source, "oidc:")}
}

func (a *appAuth) signInsOf(ctx context.Context, userID, cursor string, limit int32) (*pb.ListSignInsResponse, error) {
	log, err := a.auditLog()
	if err != nil {
		return nil, err
	}
	page, next, err := log.SignIns(ctx, userID, cursor, int(limit))
	if err != nil {
		return nil, err
	}
	out := &pb.ListSignInsResponse{NextCursor: next, SignIns: []*pb.SignIn{}}
	for _, si := range page {
		out.SignIns = append(out.SignIns, &pb.SignIn{At: timestamppb.New(si.At), Result: si.Result, Ip: si.IP, UserAgent: si.UserAgent,
			Methods: si.Methods, Factor: si.Factor, Source: si.Source})
	}
	return out, nil
}

func (a *appAuth) registerLifecycleCommands(read kernel.Rule, write func(kernel.Effect) kernel.Rule) {
	registerUserCommand(a, func() *pb.GetMyProfileRequest { return &pb.GetMyProfileRequest{} }, userCommand[*pb.GetMyProfileRequest]{
		name: "sys:auth:me:profile:get", rule: kernel.Rule{Effect: kernel.EffectReadonly},
		run: func(ctx context.Context, acc *web.Accounts, _ *pb.GetMyProfileRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			u, err := acc.Directory.Get(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			return profileReply(u), nil
		},
	})
	registerUserCommand(a, func() *pb.UpdateMyProfileRequest { return &pb.UpdateMyProfileRequest{} }, userCommand[*pb.UpdateMyProfileRequest]{
		name:   "sys:auth:me:profile:update",
		rule:   kernel.Rule{Effect: kernel.EffectIdempotent, Audit: true, MaxAge: a.lifetimes().OwnMaxAge, Agent: kernel.AgentDeny},
		target: selfOf[*pb.UpdateMyProfileRequest],
		run: func(ctx context.Context, acc *web.Accounts, req *pb.UpdateMyProfileRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			u, err := acc.UpdateProfile(ctx, p.ID, web.Profile{Name: req.Name, Email: req.Email, Locale: req.Locale, ZoneInfo: req.Zoneinfo})
			if err != nil {
				return nil, err
			}
			return profileReply(u), nil
		},
	})
	registerUserCommand(a, func() *pb.ListMySignInsRequest { return &pb.ListMySignInsRequest{} }, userCommand[*pb.ListMySignInsRequest]{
		name: "sys:auth:me:signins", rule: kernel.Rule{Effect: kernel.EffectReadonly},
		run: func(ctx context.Context, _ *web.Accounts, req *pb.ListMySignInsRequest) (proto.Message, error) {
			p, err := personOf(ctx)
			if err != nil {
				return nil, err
			}
			return a.signInsOf(ctx, p.ID, req.GetCursor(), req.GetLimit())
		},
	})
	registerUserCommand(a, func() *pb.ListUserSignInsRequest { return &pb.ListUserSignInsRequest{} }, userCommand[*pb.ListUserSignInsRequest]{
		name: "sys:auth:users:signins", rule: read, admin: true,
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ListUserSignInsRequest) (proto.Message, error) {
			if req.GetUserId() == "" {
				return nil, fault.New(fault.CodeInvalid, "name the user by userId")
			}
			if _, err := acc.Directory.Get(ctx, req.GetUserId()); err != nil {
				return nil, err
			}
			return a.signInsOf(ctx, req.GetUserId(), req.GetCursor(), req.GetLimit())
		},
	})
	registerUserCommand(a, func() *pb.ResetUserMFARequest { return &pb.ResetUserMFARequest{} }, userCommand[*pb.ResetUserMFARequest]{
		name: "sys:auth:users:resetMfa", rule: write(kernel.EffectDestructive), admin: true,
		target: on(web.ActResetMFA, func(r *pb.ResetUserMFARequest) web.Target { return web.UserTarget(r.GetUserId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ResetUserMFARequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetUserId(), "")
			if err != nil {
				return nil, err
			}
			if _, err := acc.ResetMFA(ctx, u); err != nil {
				return nil, err
			}
			out := &pb.ResetUserMFAResponse{}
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
	a.registerReviewCommands(write)
	registerUserCommand(a, func() *pb.ClearUserThrottleRequest { return &pb.ClearUserThrottleRequest{} }, userCommand[*pb.ClearUserThrottleRequest]{
		name: "sys:auth:users:clearThrottle", rule: write(kernel.EffectIdempotent), admin: true,
		target: on(web.ActClearThrottle, func(r *pb.ClearUserThrottleRequest) web.Target { return web.UserTarget(r.GetUserId()) }),
		run: func(ctx context.Context, acc *web.Accounts, req *pb.ClearUserThrottleRequest) (proto.Message, error) {
			u, err := userOf(ctx, acc, req.GetUserId(), "")
			if err != nil {
				return nil, err
			}
			if err := acc.ClearThrottle(ctx, u); err != nil {
				return nil, err
			}
			return &pb.ClearUserThrottleResponse{}, nil
		},
	})
}

func (a *appAuth) tokenExpiry(expires time.Time) (time.Time, error) {
	limit := a.web().life.tokenMax
	if limit <= 0 {
		return expires, nil
	}
	if expires.IsZero() {
		return time.Now().Add(limit), nil
	}
	if expires.After(time.Now().Add(limit)) {
		return expires, fault.Errorf(fault.CodeInvalid, "this app caps access tokens at %d days; set expires sooner", int(limit/day))
	}
	return expires, nil
}
