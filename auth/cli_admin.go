package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/kernel"
)

var errNotService = errors.New("an administrator issues tokens only to service accounts")

func secondFactors(ctx context.Context, acc *web.Accounts, userID string) (bool, error) {
	if acc.Stores.MFA != nil {
		fs, err := acc.Stores.MFA.Factors(ctx, userID)
		if err != nil || len(fs) > 0 {
			return len(fs) > 0, err
		}
	}
	if acc.Stores.Passkeys != nil {
		keys, err := acc.Stores.Passkeys.List(ctx, userID)
		return len(keys) > 0, err
	}
	return false, nil
}

func (a *appAuth) adminRevokeAll(ctx context.Context, acc *web.Accounts, who string, cio app.AdminIO, t *adminTarget) error {
	var users []identity.User
	if who == "--all" {
		t.Login, t.All = "", true
		q := identity.UserQuery{Limit: 500}
		for {
			page, next, err := acc.Directory.List(ctx, q)
			if err != nil {
				return err
			}
			users = append(users, page...)
			if next == "" {
				break
			}
			q.Cursor = next
		}
	} else {
		u, err := acc.Directory.ByLogin(ctx, who)
		if err != nil {
			return fmt.Errorf("%s: %w", who, err)
		}
		t.UserID = u.ID
		users = append(users, u)
	}
	var done, gone, failed, tokens int
	for _, u := range users {
		n, err := revokeAllOf(ctx, acc, u)
		switch {
		case errors.Is(err, identity.ErrNoUser):
			gone++
		case err != nil:
			failed++
			_, _ = fmt.Fprintf(cio.Err, "%s: %v\n", u.Login, err)
		default:
			done++
		}
		tokens += n
	}
	_, _ = fmt.Fprintf(cio.Out, "ended every session of %d users and revoked %d access tokens; %d users were deleted meanwhile, %d failed\n", done, tokens, gone, failed)
	if failed > 0 {
		return fmt.Errorf("%d of %d users still have their sessions or access tokens; run revoke-all again", failed, len(users))
	}
	return nil
}

func revokeAllOf(ctx context.Context, acc *web.Accounts, u identity.User) (int, error) {
	if _, err := acc.Directory.Get(ctx, u.ID); err != nil {
		return 0, err
	}
	if err := acc.RestampSubject(ctx, identity.SubjectUser, u.ID); err != nil {
		return 0, err
	}
	return acc.RevokeTokens(ctx, u, reasonAdmin)
}

func (a *appAuth) adminToken(ctx context.Context, acc *web.Accounts, login, name string, cio app.AdminIO, t *adminTarget) error {
	u, err := acc.Directory.ByLogin(ctx, login)
	if err != nil {
		return fmt.Errorf("%s: %w", login, err)
	}
	t.UserID = u.ID
	if u.Kind != identity.Service {
		return fmt.Errorf("%s: %w", login, errNotService)
	}
	if acc.Stores.Tokens == nil {
		return errors.New("this app keeps no access tokens")
	}
	cfg, err := a.webConfig()
	if err != nil {
		return err
	}
	var expires time.Time
	if cfg.TokenMaxAge > 0 {
		expires = time.Now().Add(cfg.TokenMaxAge)
	}
	pats := &identity.PATs{Tokens: acc.Stores.Tokens, Users: acc.Directory}
	text, _, err := pats.Issue(ctx, a.tokenPrefix(), u.ID, name, []string{"*"}, expires)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(cio.Out, text)
	return nil
}

const adminUsage = `usage: admin <command>
  create <login>           create an administrator; the password is read from stdin
  reset-password <login>   set a new password, read from stdin; every session of theirs ends
  disable-mfa <login>      remove the user's second factors and passkeys
  enable <login>           enable a disabled account
  unexpire <login>         clear the account's expiry
  grant-admin <login>      bind the administrator role to the user
  revoke-all <login>|--all end the sessions and revoke the access tokens of one user, or of
                           every user after restoring a backup
  create-token <login> <name>
                           issue an access token to a service account and print it once;
                           it expires after SCORIX_TOKEN_MAX_DAYS, 365 unless set
  list                     list every user, with disabled and expired ones marked` + rotateUsage

func (a *appAuth) runAdminWith(ctx context.Context, words []string, cio app.AdminIO) int {
	if len(words) == 0 || words[0] == "help" {
		_, _ = fmt.Fprintln(cio.Out, adminUsage)
		return app.ExitOK
	}
	verb, args := words[0], words[1:]
	if verb == rotateMasterKeyVerb {
		return a.rotateMasterKey(ctx, args, cio)
	}
	want := map[string]int{"create": 1, "reset-password": 1, "disable-mfa": 1, "enable": 1, "unexpire": 1, "grant-admin": 1, "revoke-all": 1, "create-token": 2, "list": 0}
	n, known := want[verb]
	if !known || len(args) != n {
		_, _ = fmt.Fprintln(cio.Err, adminUsage)
		return app.ExitUsage
	}
	open := a.opts.Store
	if open == nil {
		_, _ = fmt.Fprintln(cio.Err, "error: admin needs the app's user accounts:", errNoIdentity)
		return app.ExitUnavailable
	}
	stop, err := cio.Start()
	if err != nil {
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitError
	}
	defer stop()
	b, err := open(ctx, backend.OpenOptions{Service: a.host.Service})
	if err != nil {
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitUnavailable
	}
	if b.Release != nil {
		defer b.Release()
	}
	if b.Accounts == nil {
		_, _ = fmt.Fprintln(cio.Err, "error: auth.Options.Store keeps no user accounts")
		return app.ExitUnavailable
	}
	cfg, err := a.webConfig()
	if err != nil {
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitUsage
	}
	o := a.accountOptions(cfg)
	if b.Sessions != nil {
		o.Sessions = &identity.Sessions{Store: b.Sessions}
	}
	acc := web.NewAccounts(o, b.Accounts, b.Stores, nil)
	start := time.Now()
	var t adminTarget
	if verb != "list" {
		t.Login = args[0]
	}
	err = a.admin(ctx, acc, verb, args, cio, &t)
	a.recordAdmin(ctx, b, verb, t, time.Since(start), err)
	switch {
	case errors.Is(err, errNotService):
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitUsage
	case errors.Is(err, identity.ErrNoFactor), errors.Is(err, identity.ErrNoUser):
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitNotFound
	case err != nil:
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitError
	}
	return app.ExitOK
}

type adminTarget struct {
	Login  string `json:"login,omitempty"`
	UserID string `json:"userId,omitempty"`
	All    bool   `json:"all,omitempty"`
}

func (a *appAuth) recordAdmin(ctx context.Context, b backend.Backend, verb string, t adminTarget, took time.Duration, err error) {
	rec := kernel.Audit{Transport: string(kernel.ViaCLI), Procedure: "admin:" + verb, Principal: app.LocalPrincipal(), Duration: took, Err: err}
	if t != (adminTarget{}) {
		rec.Body, _ = json.Marshal(t)
	}
	if b.Stores.Audit != nil && a.web().auditLog == nil {
		cfg, cerr := a.webConfig()
		if cerr == nil {
			log := auditlog.SQLAuditor(b.Stores.Audit, cfg.auditRetention())
			log.Target = a.auditTarget
			if b.Accounts != nil {
				log.Users = b.Accounts
			}
			log.Record(ctx, rec)
		}
	}
	a.host.Audit(ctx, rec)
}

func (a *appAuth) admin(ctx context.Context, acc *web.Accounts, verb string, args []string, cio app.AdminIO, t *adminTarget) error {
	switch verb {
	case "create":
		pw, err := cio.Secret("Password for " + args[0])
		if err != nil {
			return fmt.Errorf("the password: %w", err)
		}
		u, err := acc.Create(ctx, identity.User{Login: args[0]}, pw, []string{a.firstAdminRole()})
		if err != nil {
			return err
		}
		t.UserID = u.ID
		_, _ = fmt.Fprintf(cio.Out, "created the administrator %s\n", args[0])
	case "reset-password":
		u, err := acc.Directory.ByLogin(ctx, args[0])
		if err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		t.UserID = u.ID
		pw, err := cio.Secret("New password for " + args[0])
		if err != nil {
			return fmt.Errorf("the password: %w", err)
		}
		if _, err := acc.SetPassword(ctx, u, pw, false, ""); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cio.Out, "set a new password for %s; their sessions end\n", args[0])
		if u.Disabled {
			_, _ = fmt.Fprintf(cio.Out, "%s is disabled and still cannot sign in\n", args[0])
		}
	case "disable-mfa":
		u, err := acc.Directory.ByLogin(ctx, args[0])
		if err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		t.UserID = u.ID
		if has, err := secondFactors(ctx, acc, u.ID); err != nil || !has {
			return cmp.Or(err, fmt.Errorf("%s: %w", args[0], identity.ErrNoFactor))
		}
		if _, err := acc.ResetMFA(ctx, u); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cio.Out, "removed the second factors and passkeys of %s\n", args[0])
	case "enable", "unexpire":
		u, err := acc.Directory.ByLogin(ctx, args[0])
		if err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		t.UserID = u.ID
		disabled, never := false, time.Time{}
		change := web.UserChange{Disabled: &disabled}
		if verb == "unexpire" {
			change = web.UserChange{ExpiresAt: &never}
		}
		if _, err := acc.Update(ctx, u.ID, change); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cio.Out, "%s: %s done\n", args[0], verb)
	case "grant-admin":
		u, err := acc.Directory.ByLogin(ctx, args[0])
		if err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		t.UserID = u.ID
		if err := acc.Bind(ctx, identity.RoleBinding{SubjectKind: identity.SubjectUser, SubjectID: u.ID, Role: a.firstAdminRole()}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cio.Out, "%s now holds %s\n", args[0], a.firstAdminRole())
	case "revoke-all":
		return a.adminRevokeAll(ctx, acc, args[0], cio, t)
	case "create-token":
		return a.adminToken(ctx, acc, args[0], args[1], cio, t)
	case "list":
		tw := tabwriter.NewWriter(cio.Out, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "LOGIN\tNAME\tSOURCE\tROLES\tSTATE")
		q := identity.UserQuery{Limit: 500}
		for {
			page, next, err := acc.Directory.List(ctx, q)
			if err != nil {
				return err
			}
			for _, u := range page {
				roles, err := acc.Roles(ctx, u)
				if err != nil {
					return err
				}
				state := "active"
				switch {
				case u.Disabled:
					state = "disabled"
				case u.Expired(time.Now()):
					state = "expired"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", u.Login, u.Name, u.Source, strings.Join(roles, ","), state)
			}
			if next == "" {
				break
			}
			q.Cursor = next
		}
		return tw.Flush()
	}
	return nil
}
