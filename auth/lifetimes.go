package auth

import (
	"cmp"
	"time"

	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/auth/internal/web"
)

// Lifetimes bounds each link, code and fresh sign-in; a zero field keeps its default from
// DefaultLifetimes. SCORIX_WEB_INVITE_TTL and SCORIX_WEB_RESET_TTL override Invite and Reset.
type Lifetimes struct {
	Invite, Reset, MagicLink, TOTPEnrol         time.Duration
	AdminMaxAge, OwnMaxAge, SessionRevokeMaxAge time.Duration
	Stamp                                       time.Duration
}

// DefaultLifetimes is what a zero Lifetimes field means.
var DefaultLifetimes = Lifetimes{
	Invite: web.DefaultLifetimes.Invite, Reset: web.DefaultLifetimes.Reset, MagicLink: web.DefaultLifetimes.MagicLink,
	TOTPEnrol: web.DefaultLifetimes.TOTPEnrol, AdminMaxAge: 15 * time.Minute, OwnMaxAge: 5 * time.Minute,
	SessionRevokeMaxAge: 15 * time.Minute, Stamp: 30 * time.Second,
}

func (l Lifetimes) or() Lifetimes {
	d := DefaultLifetimes
	return Lifetimes{
		Invite: cmp.Or(l.Invite, d.Invite), Reset: cmp.Or(l.Reset, d.Reset), MagicLink: cmp.Or(l.MagicLink, d.MagicLink),
		TOTPEnrol: cmp.Or(l.TOTPEnrol, d.TOTPEnrol), AdminMaxAge: cmp.Or(l.AdminMaxAge, d.AdminMaxAge),
		OwnMaxAge: cmp.Or(l.OwnMaxAge, d.OwnMaxAge), SessionRevokeMaxAge: cmp.Or(l.SessionRevokeMaxAge, d.SessionRevokeMaxAge),
		Stamp: cmp.Or(l.Stamp, d.Stamp),
	}
}

func (a *appAuth) lifetimes() Lifetimes { return a.opts.Lifetimes.or() }

func (a *appAuth) webLifetimes(c WebAuth) web.Lifetimes {
	l := a.lifetimes()
	return web.Lifetimes{Invite: cmp.Or(c.InviteTTL, l.Invite), Reset: cmp.Or(c.ResetTTL, l.Reset), MagicLink: l.MagicLink, TOTPEnrol: l.TOTPEnrol}
}

func (a *appAuth) accountOptions(c WebAuth) web.Options {
	return web.Options{
		AdminRole: a.firstAdminRole(), Guard: a.guard, Lifetimes: a.webLifetimes(c),
		SingleFactorMin: c.PasswordMin, Policy: password.Policy{Min: c.PasswordMinMFA, Words: a.passwordWords(c)}, TempPasswordTTL: c.TempPasswordTTL,
	}
}

func (a *appAuth) passwordWords(c WebAuth) []string {
	return append([]string{a.host.Title, a.host.Service, a.opts.Pages.Title}, c.PasswordWords...)
}
