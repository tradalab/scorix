package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	jsqlx "github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/events"
	"github.com/tradalab/scorix/auth/identity/sqlstore/provider"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/module/sqlx"
)

func useSQL(a *appAuth) *sqlx.Module {
	db := sqlx.New()
	db.RegisterDriver("sqlite", sqliteWithoutFsync)
	a.Module(db)
	a.opts.Store = provider.New(db.SQL, "sqlite")
	return db
}

func sqliteWithoutFsync(dsn string) (*jsqlx.DB, error) {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return jsqlx.Connect("sqlite", dsn+sep+"_pragma=synchronous(OFF)")
}

func TestWebLocalNeedsAnExplicitIdentityBackend(t *testing.T) {
	t.Setenv("SCORIX_WEB_LOCAL", "1")
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.prepareWebSessions()
	if err := a.web().err; err == nil || !strings.Contains(err.Error(), "auth.Options.Store") {
		t.Fatalf("err = %v, want it to name auth.Options.Store", err)
	}
}

func TestOptionsWebIsUsedWholeAndTheEnvironmentIsNotRead(t *testing.T) {
	t.Setenv("SCORIX_WEB_LOCAL", "maybe")
	t.Setenv("SCORIX_WEB_SESSIONS", "redis")
	t.Setenv("SCORIX_WEB_DORMANT_DAYS", "30")
	fromEnv, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fromEnv.web().err; err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_LOCAL") {
		t.Fatalf("with no Options.Web the environment was not read: %v", err)
	}
	given, err := newAppWith(app.Options{URL: "scorix://app/index.html"}, Options{Web: &WebAuth{Sessions: "memory"}})
	if err != nil {
		t.Fatal(err)
	}
	w := given.web()
	if w.err != nil || w.cfg.Local || w.cfg.Sessions != "memory" || w.life.dormant != 0 {
		t.Fatalf("Options.Web was mixed with the environment: %+v %v", w.cfg, w.err)
	}
	checked, err := newAppWith(app.Options{URL: "scorix://app/index.html"}, Options{Web: &WebAuth{LocalAdminOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := checked.web().err; err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_LOCAL_ADMIN_ONLY") {
		t.Fatalf("Options.Web skipped validation: %v", err)
	}
}

func TestTheFirstAdminVariablesAreReadWithTheRest(t *testing.T) {
	t.Setenv("SCORIX_WEB_ADMIN_LOGIN", "root")
	t.Setenv("SCORIX_WEB_ADMIN_PASSWORD_FILE", "/run/secrets/pw")
	c, err := WebFromEnv()
	if err != nil || c.FirstAdminLogin != "root" || c.FirstAdminPasswordFile != "/run/secrets/pw" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestConflictingPolicySourcesRefuseToStart(t *testing.T) {
	roles := []authz.Role{{Name: "viewer", Permissions: []string{"doc.read"}}}
	claims := &WebAuth{ClaimRoles: map[string][]string{"devs": {"viewer"}}}
	engine := authz.NewClaimEngine(roles, func(context.Context, string) []string { return nil })
	allowAll := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	for name, c := range map[string]struct {
		opts app.Options
		web  *WebAuth
		mode string
	}{
		"a policy and claim roles":          {opts: app.Options{Policy: allowAll}, web: claims},
		"a policy and allow-all":            {opts: app.Options{Policy: allowAll, Authz: app.Authz{AllowAll: true}}},
		"allow-all and an engine":           {opts: app.Options{Authz: app.Authz{AllowAll: true, Engine: engine}}},
		"a policy and an engine":            {opts: app.Options{Policy: allowAll, Authz: app.Authz{Engine: engine}}},
		"allow-all by mode and claim roles": {web: claims, mode: "allow-all"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SCORIX_AUTHZ_MODE", c.mode)
			c.opts.URL = "scorix://app/index.html"
			c.opts.Authz.Roles = roles
			a, err := newAppWith(c.opts, Options{Web: c.web})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.startAuthz(true); err == nil || !strings.Contains(err.Error(), "conflicting sources of permissions") {
				t.Fatalf("started: %v", err)
			}
		})
	}
}

func TestClaimRolesMustBeDeclaredRoles(t *testing.T) {
	a, err := newAppWith(app.Options{URL: "scorix://app/index.html"}, Options{Web: &WebAuth{ClaimRoles: map[string][]string{"devs": {"console.write"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.web().err; err == nil || !strings.Contains(err.Error(), `"console.write"`) {
		t.Fatalf("a permission name stood in for a role: %v", err)
	}
}

func TestClaimRolesAndBindingsBothCount(t *testing.T) {
	t.Setenv("SCORIX_WEB_ROLES", "devs:editor")
	u := docApp(t, app.Authz{})
	_, asAna := u.person(t, "ana", "viewer")
	_, asBo := u.person(t, "bo")
	inDevs := func(ctx context.Context) context.Context { return identity.WithGroups(ctx, []string{"devs"}) }
	for name, c := range map[string]struct {
		ctx  context.Context
		perm string
		ok   bool
	}{
		"a binding alone":                 {asAna, "doc.read", true},
		"no claim, no binding":            {asAna, "doc.write", false},
		"the claim role beside a binding": {inDevs(asAna), "doc.write", true},
		"the binding beside a claim role": {inDevs(asAna), "doc.read", true},
		"a claim role with no binding":    {inDevs(asBo), "doc.write", true},
		"neither grants what none holds":  {inDevs(asBo), "doc.share", false},
		"no group and no binding":         {asBo, "doc.read", false},
	} {
		_, err := u.call(c.ctx, "app:"+c.perm, nil)
		if (err == nil) != c.ok {
			t.Errorf("%s: %s gave %v", name, c.perm, err)
		}
	}
	me, err := u.call(inDevs(asAna), "sys:auth:me", nil)
	if err != nil || !slices.Equal(strs(me["permissions"]), []string{"doc.read", "doc.write"}) {
		t.Fatalf("me = %v %v, want the binding's and the claim role's permissions", me["permissions"], err)
	}
}

func TestAUserManagerCannotGrantRolesTheyDoNotHold(t *testing.T) {
	roles := []authz.Role{
		{Name: "helpdesk", Permissions: []string{app.PermUsersManage, app.PermRolesGrant}},
		{Name: "auditor", Permissions: []string{app.PermAuditRead}},
		{Name: "owner", Permissions: []string{app.PermUsersManage, app.PermRolesGrant, app.PermAuditRead}},
	}
	u := bootWith(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "owner"}}, nil)
	_, root := u.person(t, "root", "owner")
	_, asHelp := u.person(t, "help", "helpdesk")
	cy, _ := u.person(t, "cy")
	denied := func(what string, err error) {
		t.Helper()
		if fault.CodeOf(err) != fault.CodeDenied {
			t.Errorf("%s: %v, want denied", what, err)
		}
	}
	_, err := u.call(asHelp, "sys:auth:users:create", map[string]any{"login": "dan", "password": strongPassword, "roles": []string{"auditor"}})
	denied("creating a user with a role holding a permission the manager lacks", err)
	if _, err := u.call(asHelp, "sys:auth:users:create", map[string]any{"login": "eve", "password": strongPassword, "roles": []string{"helpdesk"}}); err != nil {
		t.Errorf("creating a user with the manager's own role: %v", err)
	}
	_, err = u.call(asHelp, "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": cy.ID, "role": "auditor"})
	denied("binding a role the manager does not hold", err)
	_, err = u.call(asHelp, "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": cy.ID, "role": "owner"})
	denied("binding the superuser role", err)
	_, err = u.call(asHelp, "sys:auth:users:invite", map[string]any{"login": "fay", "roles": []string{"owner"}})
	denied("inviting into the superuser role", err)
	if _, err := u.call(root, "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": cy.ID, "role": "owner"}); err != nil {
		t.Errorf("the superuser binding the superuser role: %v", err)
	}
	if _, err := u.call(root, "sys:auth:bindings:grant", map[string]any{"subjectKind": "user", "subjectId": cy.ID, "role": "auditor"}); err != nil {
		t.Errorf("the superuser binding any role: %v", err)
	}
	_, err = u.call(asHelp, "sys:auth:bindings:revoke", map[string]any{"subjectKind": "user", "subjectId": cy.ID, "role": "owner"})
	denied("taking the superuser role", err)
}

func TestTheAdminPermissionIsSplitAndTheBuiltInAdminHoldsEveryPart(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	for name, perm := range map[string]string{
		"sys:auth:users:create":         app.PermUsersManage,
		"sys:auth:users:resetMfa":       app.PermUsersManage,
		"sys:auth:invites:list":         app.PermUsersManage,
		"sys:auth:users:tokens:revoke":  app.PermUsersManage,
		"sys:auth:users:signins":        app.PermUsersManage,
		"sys:auth:bindings:grant":       app.PermRolesGrant,
		"sys:auth:teams:addMember":      app.PermRolesGrant,
		"sys:auth:grants:list":          app.PermRolesGrant,
		"sys:auth:explain":              app.PermRolesGrant,
		"sys:auth:users:sessions":       app.PermSessionsRevoke,
		"sys:auth:users:revokeSessions": app.PermSessionsRevoke,
		"sys:auth:audit:list":           app.PermAuditRead,
	} {
		if got := u.ruleOf(name).Permission; got != perm {
			t.Errorf("%s needs %q, want %q", name, got, perm)
		}
		if !slices.Contains(app.DefaultAdminRole().Permissions, perm) {
			t.Errorf("the built-in admin role lacks %s", perm)
		}
	}
}

func TestATokenPrefixBrandsTokensAndOnlyThoseSignIn(t *testing.T) {
	roles := []authz.Role{{Name: "viewer", Permissions: []string{app.PermTokensOwn}}, {Name: "admin", Permissions: []string{app.PermUsersManage, app.PermRolesGrant}}}
	u := bootWithAuth(t, filepath.Join(t.TempDir(), "app.db"), app.Options{Authz: app.Authz{Roles: roles, Superuser: "admin"}}, Options{TokenPrefix: "acme"}, nil)
	_, asAna := u.person(t, "ana", "viewer")
	made, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	if err != nil {
		t.Fatal(err)
	}
	token, _ := made["token"].(string)
	if !strings.HasPrefix(token, "acme_") {
		t.Fatalf("token %q does not carry the app's prefix", token)
	}
	ctx, err := u.bearer(t, token)
	if err != nil {
		t.Fatalf("the branded token did not sign in: %v", err)
	}
	if p, _ := kernel.PrincipalFrom(ctx); p.ID == "" {
		t.Fatal("the branded token signed in nobody")
	}
	bad, err := newAppWith(app.Options{URL: "scorix://app/index.html"}, Options{TokenPrefix: "Acme_"})
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.web().err; err == nil || !strings.Contains(err.Error(), "TokenPrefix") {
		t.Fatalf("a prefix with capitals and an underscore was taken: %v", err)
	}
}

func writePEM(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "set.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheSETReceiverIsConfiguredFromTheEnvironment(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan jwt.MapClaims, 16)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		claims := jwt.MapClaims{}
		tok, err := jwt.ParseWithClaims(string(raw), claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
			jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer("https://app.example"), jwt.WithAudience("https://receiver.example"))
		if err != nil || tok.Header["kid"] != "set-1" || r.Header.Get("Content-Type") != events.SETMediaType {
			t.Errorf("an unverifiable SET: %v %v %q", err, tok.Header, r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got <- claims
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	t.Setenv("SCORIX_WEB_ORIGIN", "https://app.example")
	t.Setenv("SCORIX_WEB_SET_URL", receiver.URL)
	t.Setenv("SCORIX_WEB_SET_KEY_FILE", writePEM(t, key))
	t.Setenv("SCORIX_WEB_SET_KID", "set-1")
	t.Setenv("SCORIX_WEB_SET_AUDIENCE", "https://receiver.example")
	masterKey(t)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	ana, _ := u.person(t, "ana")
	if _, err := u.call(root, "sys:auth:users:disable", map[string]any{"id": ana.ID}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case c := <-got:
			evs, _ := c["events"].(map[string]any)
			sub, _ := c["sub_id"].(map[string]any)
			if _, ok := evs[events.SETAccountDisabled]; ok && sub["sub"] == ana.ID {
				return
			}
		case <-deadline:
			t.Fatal("the account-disabled SET never reached the receiver")
		}
	}
}

func TestSETSettingsAreCheckedAtStartup(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	good, curve, wrong := writePEM(t, ec), writePEM(t, p384), writePEM(t, ed)
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no key":               {map[string]string{"SCORIX_WEB_SET_URL": "https://r.example/set"}, "SCORIX_WEB_SET_KEY_FILE"},
		"an ed25519 key":       {map[string]string{"SCORIX_WEB_SET_URL": "https://r.example/set", "SCORIX_WEB_SET_KEY_FILE": wrong}, "want EC P-256 or RSA"},
		"a P-384 key":          {map[string]string{"SCORIX_WEB_SET_URL": "https://r.example/set", "SCORIX_WEB_SET_KEY_FILE": curve}, "want P-256"},
		"plain http":           {map[string]string{"SCORIX_WEB_SET_URL": "http://r.example/set", "SCORIX_WEB_SET_KEY_FILE": good}, "https"},
		"no issuer":            {map[string]string{"SCORIX_WEB_SET_URL": "https://r.example/set", "SCORIX_WEB_SET_KEY_FILE": good}, "SCORIX_WEB_SET_ISSUER"},
		"a key and no URL":     {map[string]string{"SCORIX_WEB_SET_KEY_FILE": good}, "SCORIX_WEB_SET_URL"},
		"http on localhost":    {map[string]string{"SCORIX_WEB_SET_URL": "http://localhost:9000/set", "SCORIX_WEB_SET_KEY_FILE": good, "SCORIX_WEB_SET_ISSUER": "https://app.example"}, ""},
		"issuer is the origin": {map[string]string{"SCORIX_WEB_SET_URL": "https://r.example/set", "SCORIX_WEB_SET_KEY_FILE": good, "SCORIX_WEB_ORIGIN": "https://app.example"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c2, err := webAuthFrom(func(k string) string { return c.env[k] }, nil)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
			if c.want == "" {
				s, err := c2.setSigner()
				if err != nil || s.Issuer != "https://app.example" || s.Method != jwt.SigningMethodES256 {
					t.Fatalf("signer %+v %v", s, err)
				}
			}
		})
	}
}
