package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity/auditlog"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/password"
	"github.com/tradalab/scorix/auth/internal/web"
	"github.com/tradalab/scorix/auth/internal/webauth"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webreq"
)

// WebAuth is how web mode signs people in; each field is the SCORIX_WEB_* variable auth.md
// names for it. Options.Web, when set, is used whole and no such variable is read.
type WebAuth struct {
	Sessions        string
	Local           bool
	LocalAdminOnly  bool
	Htpasswd        string
	Providers       []OIDCProvider
	Proxies         []kernel.Authenticator
	ClientIPProxies []netip.Prefix
	ClaimRoles      map[string][]string
	RolesClaim      string
	MFARequired     []string
	MFAACR          string
	Passkeys        bool
	PasskeyRPID     string
	PasskeyOrigins  []string
	Origin          string
	DormantAfter    time.Duration
	OIDCMaxAge      time.Duration
	TokenMaxAge     time.Duration
	BreachCheck     bool

	SETURL      string
	SETKeyFile  string
	SETKeyID    string
	SETIssuer   string
	SETAudience []string

	FirstAdminLogin        string
	FirstAdminPasswordFile string
	// AdminReset re-creates or resets FirstAdminLogin on every start; SCORIX_WEB_ADMIN_RESET=1 sets it.
	AdminReset bool

	CookieName string

	SessionIdle, SessionAbsolute time.Duration

	TempPasswordTTL time.Duration

	// InviteTTL and ResetTTL override Options.Lifetimes; SCORIX_WEB_INVITE_TTL and
	// SCORIX_WEB_RESET_TTL fill them.
	InviteTTL, ResetTTL time.Duration
	// PasswordMin is the shortest password of a user with no second factor, at least 15;
	// PasswordMinMFA that of one with a second factor, at least 8. 0 keeps the floor.
	PasswordMin, PasswordMinMFA int
	// PasswordWords are names, as of the organization and its products, that a password may not
	// be made of; the app's title and service always count. SCORIX_WEB_PASSWORD_WORDS fills it.
	PasswordWords []string
	// MFASessionIdle and MFASessionAbsolute cap a session signed in with a second factor;
	// 0 keeps SessionIdle and SessionAbsolute.
	MFASessionIdle, MFASessionAbsolute time.Duration

	AuditRetention time.Duration
	// AuditSink also receives every audit record, such as for a SIEM; SCORIX_AUDIT_SINK fills it.
	AuditSink auditlog.Sink
	// ExpiryNotice is how long before an account, role binding or token expires its user gets a
	// notice: 0 is 7 days, negative is never; SCORIX_WEB_EXPIRY_NOTICE_DAYS fills it, 0 for never.
	ExpiryNotice time.Duration
}

// OIDCProvider is one OpenID Provider web mode signs people in with; Name empty is the
// unnamed SCORIX_WEB_OIDC_* set.
type OIDCProvider struct {
	Name, Label, Issuer, ClientID, ClientSecret string
	Scopes                                      []string
	RedirectURL, UserClaim, GroupsClaim         string
	HTTP                                        *http.Client
	// AllowedGroups and AllowedDomains limit who is created on a first sign-in, or every sign-in
	// when no directory keeps users; Approval creates them disabled until an administrator enables them.
	AllowedGroups, AllowedDomains []string
	Approval                      bool
	// EmailTrusted takes an email as verified when the provider sends no email_verified claim.
	EmailTrusted bool
	// MFAACR and MFAAMR are this provider's values that count as SCORIX_WEB_MFA_ACR.
	MFAACR, MFAAMR []string
}

// WebFromEnv reads WebAuth from the environment, refusing a value it cannot read with an
// error naming the variable.
func WebFromEnv() (WebAuth, error) {
	return webAuthFrom(os.Getenv, os.Environ())
}

func webAuthFrom(getenv func(string) string, environ []string) (WebAuth, error) {
	var (
		c   WebAuth
		err error
	)
	flag := func(name string) (bool, error) {
		switch v := getenv(name); v {
		case "", "0":
			return false, nil
		case "1":
			return true, nil
		default:
			return false, fmt.Errorf("scorix web: %s is %q; set 1 or leave it unset", name, v)
		}
	}
	c.Sessions = getenv("SCORIX_WEB_SESSIONS")
	if c.Local, err = flag("SCORIX_WEB_LOCAL"); err != nil {
		return c, err
	}
	if c.LocalAdminOnly, err = flag("SCORIX_WEB_LOCAL_ADMIN_ONLY"); err != nil {
		return c, err
	}
	c.Htpasswd = getenv("SCORIX_WEB_HTPASSWD")
	providers, err := web.ProvidersFromEnv(getenv, environ)
	if err != nil {
		return c, err
	}
	for _, p := range providers {
		c.Providers = append(c.Providers, OIDCProvider{Name: p.Name, Label: p.Label, Issuer: p.Issuer, ClientID: p.ClientID,
			ClientSecret: p.ClientSecret, Scopes: p.Scopes, RedirectURL: p.RedirectURL, UserClaim: p.UserClaim, GroupsClaim: p.GroupsClaim,
			AllowedGroups: p.Admit.AllowedGroups, AllowedDomains: p.Admit.AllowedDomains, Approval: p.Admit.Approval, EmailTrusted: p.Admit.EmailTrusted, MFAACR: p.MFA.ACR, MFAAMR: p.MFA.AMR})
	}
	if c.Proxies, err = webauth.FromEnv(getenv); err != nil {
		return c, err
	}
	trust, _, err := webreq.TrustFromEnv(getenv)
	if err != nil {
		return c, err
	}
	c.ClientIPProxies = trust.Proxies()
	if spec := getenv("SCORIX_WEB_ROLES"); spec != "" {
		if c.ClaimRoles, err = webauth.ParseClaimRoles(spec); err != nil {
			return c, err
		}
	}
	c.RolesClaim = getenv("SCORIX_WEB_ROLES_CLAIM")
	c.MFARequired = commaList(getenv("SCORIX_WEB_MFA_REQUIRED"))
	c.MFAACR = getenv("SCORIX_WEB_MFA_ACR")
	if c.Passkeys, err = flag("SCORIX_WEB_PASSKEYS"); err != nil {
		return c, err
	}
	c.PasskeyRPID = getenv("SCORIX_WEB_PASSKEY_RPID")
	c.PasskeyOrigins = commaList(getenv("SCORIX_WEB_PASSKEY_ORIGINS"))
	c.Origin = getenv("SCORIX_WEB_ORIGIN")
	for _, d := range []struct {
		to   *time.Duration
		name string
	}{{&c.DormantAfter, "SCORIX_WEB_DORMANT_DAYS"}, {&c.TokenMaxAge, "SCORIX_TOKEN_MAX_DAYS"}, {&c.OIDCMaxAge, "SCORIX_WEB_OIDC_MAX_AGE_DAYS"}} {
		if *d.to, err = wholeDays(getenv, d.name); err != nil {
			return c, err
		}
	}
	if getenv("SCORIX_TOKEN_MAX_DAYS") == "" {
		c.TokenMaxAge = defaultTokenMaxAge
	}
	switch v := getenv("SCORIX_PASSWORD_BREACH_CHECK"); v {
	case "", "off":
	case "hibp":
		c.BreachCheck = true
	default:
		return c, fmt.Errorf("scorix: SCORIX_PASSWORD_BREACH_CHECK is %q; set hibp or leave it unset", v)
	}
	c.SETURL = getenv("SCORIX_WEB_SET_URL")
	c.SETKeyFile = getenv("SCORIX_WEB_SET_KEY_FILE")
	c.SETKeyID = getenv("SCORIX_WEB_SET_KID")
	c.SETIssuer = getenv("SCORIX_WEB_SET_ISSUER")
	c.SETAudience = commaList(getenv("SCORIX_WEB_SET_AUDIENCE"))
	c.FirstAdminLogin = getenv("SCORIX_WEB_ADMIN_LOGIN")
	c.FirstAdminPasswordFile = getenv("SCORIX_WEB_ADMIN_PASSWORD_FILE")
	if c.AdminReset, err = flag("SCORIX_WEB_ADMIN_RESET"); err != nil {
		return c, err
	}
	c.CookieName = getenv("SCORIX_WEB_COOKIE_NAME")
	switch c.ExpiryNotice, err = wholeDays(getenv, "SCORIX_WEB_EXPIRY_NOTICE_DAYS"); {
	case err != nil:
		return c, err
	case c.ExpiryNotice == 0 && getenv("SCORIX_WEB_EXPIRY_NOTICE_DAYS") != "":
		c.ExpiryNotice = -1
	}
	if c.AuditSink, err = auditlog.OpenSink(getenv(auditlog.EnvSink)); err != nil {
		return c, err
	}
	if c.AuditRetention, err = auditRetentionFrom(getenv); err != nil {
		return c, err
	}
	if v := getenv("SCORIX_WEB_TEMP_PASSWORD_TTL"); v != "" {
		if c.TempPasswordTTL, err = time.ParseDuration(v); err != nil || c.TempPasswordTTL <= 0 {
			return c, fmt.Errorf("scorix web: SCORIX_WEB_TEMP_PASSWORD_TTL is %q; set a duration above 0 such as 72h", v)
		}
	}
	for _, d := range []struct {
		to   *time.Duration
		name string
	}{{&c.SessionIdle, "SCORIX_WEB_SESSION_IDLE"}, {&c.SessionAbsolute, "SCORIX_WEB_SESSION_ABSOLUTE"},
		{&c.MFASessionIdle, "SCORIX_WEB_MFA_SESSION_IDLE"}, {&c.MFASessionAbsolute, "SCORIX_WEB_MFA_SESSION_ABSOLUTE"},
		{&c.InviteTTL, "SCORIX_WEB_INVITE_TTL"}, {&c.ResetTTL, "SCORIX_WEB_RESET_TTL"}} {
		if v := getenv(d.name); v != "" {
			if *d.to, err = time.ParseDuration(v); err != nil || *d.to <= 0 {
				return c, fmt.Errorf("scorix web: %s is %q; set a duration above 0 such as 8h", d.name, v)
			}
		}
	}
	for _, n := range []struct {
		to   *int
		name string
	}{{&c.PasswordMin, "SCORIX_WEB_PASSWORD_MIN"}, {&c.PasswordMinMFA, "SCORIX_WEB_PASSWORD_MIN_MFA"}} {
		if v := getenv(n.name); v != "" {
			if *n.to, err = strconv.Atoi(v); err != nil {
				return c, fmt.Errorf("scorix web: %s is %q; set a whole number of characters", n.name, v)
			}
		}
	}
	c.PasswordWords = commaList(getenv("SCORIX_WEB_PASSWORD_WORDS"))
	return c, c.validate()
}

const (
	minMFAPassword     = 8
	defaultTokenMaxAge = 365 * day
)

func commaList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (c WebAuth) validate() error {
	var errs []error
	switch c.Sessions {
	case "", "memory", "sql":
	default:
		errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_SESSIONS is %q; set memory or sql", c.Sessions))
	}
	if c.AdminReset && (!c.Local || c.FirstAdminLogin == "" || c.FirstAdminPasswordFile == "") {
		errs = append(errs, errors.New("scorix web: SCORIX_WEB_ADMIN_RESET=1 needs SCORIX_WEB_LOCAL=1, SCORIX_WEB_ADMIN_LOGIN and SCORIX_WEB_ADMIN_PASSWORD_FILE"))
	}
	if c.LocalAdminOnly && !c.Local {
		errs = append(errs, errors.New("scorix web: SCORIX_WEB_LOCAL_ADMIN_ONLY=1 needs SCORIX_WEB_LOCAL=1"))
	}
	if c.Passkeys && !c.Local {
		errs = append(errs, errors.New("scorix web: SCORIX_WEB_PASSKEYS=1 needs SCORIX_WEB_LOCAL=1"))
	}
	if len(c.Providers) > 1 && !c.Local {
		errs = append(errs, errors.New("scorix web: more than one OIDC provider needs SCORIX_WEB_LOCAL=1, the directory that tells two providers' users of one name apart; add SCORIX_WEB_LOCAL_ADMIN_ONLY=1 to keep the sign-in form to administrators"))
	}
	for _, p := range c.Providers {
		if p.Approval && !c.Local {
			errs = append(errs, fmt.Errorf("scorix web: %sAPPROVAL=1 needs SCORIX_WEB_LOCAL=1, the directory the new user waits in", web.ProviderEnv(strings.ToUpper(p.Name))))
		}
	}
	if c.Origin != "" {
		if _, err := originOf(c.Origin); err != nil {
			errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_ORIGIN: %w", err))
		}
	}
	for _, o := range c.PasskeyOrigins {
		if _, err := originOf(o); err != nil {
			errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_PASSKEY_ORIGINS: %w", err))
		}
	}
	for group, roles := range c.ClaimRoles {
		if group == "" || len(roles) == 0 {
			errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_ROLES maps group %q to no role", group))
		}
	}
	if len(c.ClaimRoles) > 0 {
		if _, err := c.roleMapping(); err != nil {
			errs = append(errs, fmt.Errorf("scorix web: %w", err))
		}
	}
	if c.CookieName != "" {
		if err := web.CheckCookieStem(c.CookieName); err != nil {
			errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_COOKIE_NAME %w", err))
		}
	}
	if c.SessionIdle < 0 || c.SessionAbsolute < 0 {
		errs = append(errs, errors.New("scorix web: SessionIdle and SessionAbsolute are 0 for the default or above it"))
	}
	if c.SessionIdle > 0 && c.SessionAbsolute > 0 && c.SessionIdle > c.SessionAbsolute {
		errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_SESSION_IDLE %v is longer than SCORIX_WEB_SESSION_ABSOLUTE %v", c.SessionIdle, c.SessionAbsolute))
	}
	if c.PasswordMin != 0 && c.PasswordMin < password.SingleFactorMin {
		errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_PASSWORD_MIN is %d; a password used alone needs at least %d characters (NIST SP 800-63B-4)", c.PasswordMin, password.SingleFactorMin))
	}
	if c.PasswordMinMFA != 0 && c.PasswordMinMFA < minMFAPassword {
		errs = append(errs, fmt.Errorf("scorix web: SCORIX_WEB_PASSWORD_MIN_MFA is %d; a password with a second factor needs at least %d characters (NIST SP 800-63B-4)", c.PasswordMinMFA, minMFAPassword))
	}
	if c.MFASessionIdle < 0 || c.MFASessionAbsolute < 0 || c.InviteTTL < 0 || c.ResetTTL < 0 {
		errs = append(errs, errors.New("scorix web: MFASessionIdle, MFASessionAbsolute, InviteTTL and ResetTTL are 0 for the default or above it"))
	}
	if c.TempPasswordTTL < 0 {
		errs = append(errs, errors.New("scorix web: TempPasswordTTL is 0 for 72 hours or above it"))
	}
	if c.DormantAfter < 0 || c.OIDCMaxAge < 0 || c.TokenMaxAge < 0 {
		errs = append(errs, errors.New("scorix web: DormantAfter, OIDCMaxAge and TokenMaxAge are 0 for off or above it"))
	}
	if c.AuditRetention < 0 {
		errs = append(errs, errors.New("scorix web: AuditRetention must not be negative, 0 means 90 days"))
	}
	if _, err := c.setSigner(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c WebAuth) setSigner() (*events.SETSigner, error) {
	if c.SETURL == "" {
		if c.SETKeyFile != "" || c.SETKeyID != "" || c.SETIssuer != "" || len(c.SETAudience) > 0 {
			return nil, errors.New("scorix web: SCORIX_WEB_SET_KEY_FILE, _KID, _ISSUER and _AUDIENCE need SCORIX_WEB_SET_URL, the receiver")
		}
		return nil, nil
	}
	if err := setReceiverURL(c.SETURL); err != nil {
		return nil, err
	}
	if c.SETKeyFile == "" {
		return nil, errors.New("scorix web: SCORIX_WEB_SET_URL needs SCORIX_WEB_SET_KEY_FILE, a PEM EC P-256 or RSA private key")
	}
	raw, err := os.ReadFile(c.SETKeyFile)
	if err != nil {
		return nil, fmt.Errorf("scorix web: SCORIX_WEB_SET_KEY_FILE: %w", err)
	}
	method, key, err := events.ParseSETKey(raw)
	if err != nil {
		return nil, fmt.Errorf("scorix web: SCORIX_WEB_SET_KEY_FILE: %w", err)
	}
	issuer := c.SETIssuer
	if issuer == "" {
		issuer, _ = originOf(c.Origin)
	}
	if issuer == "" {
		return nil, errors.New("scorix web: SCORIX_WEB_SET_URL needs an issuer; set SCORIX_WEB_SET_ISSUER or SCORIX_WEB_ORIGIN")
	}
	return &events.SETSigner{Issuer: issuer, Audience: c.SETAudience, Method: method, Key: key, KeyID: c.SETKeyID}, nil
}

func setReceiverURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("scorix web: SCORIX_WEB_SET_URL is %q; set the receiver's https URL", raw)
	}
	switch {
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && loopbackHost(u.Hostname()):
		return nil
	}
	return fmt.Errorf("scorix web: SCORIX_WEB_SET_URL is %q; a receiver must be https, http only on localhost", raw)
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func (a *appAuth) webConfig() (WebAuth, error) {
	if a.opts.Web != nil {
		return *a.opts.Web, a.opts.Web.validate()
	}
	return WebFromEnv()
}

func (c WebAuth) mfaACR() string {
	if c.MFAACR != "" {
		return c.MFAACR
	}
	return "mfa"
}

func (c WebAuth) webProviders() []web.Provider {
	out := make([]web.Provider, 0, len(c.Providers))
	for _, p := range c.Providers {
		out = append(out, web.Provider{Name: p.Name, Label: p.Label, Issuer: p.Issuer, ClientID: p.ClientID, ClientSecret: p.ClientSecret,
			Scopes: p.Scopes, RedirectURL: p.RedirectURL, UserClaim: p.UserClaim, GroupsClaim: p.GroupsClaim, HTTP: p.HTTP,
			Admit: web.Admission{AllowedGroups: p.AllowedGroups, AllowedDomains: p.AllowedDomains, Approval: p.Approval, EmailTrusted: p.EmailTrusted},
			MFA:   web.AcceptedMFA{ACR: p.MFAACR, AMR: p.MFAAMR}})
	}
	return out
}
