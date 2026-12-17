package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
)

func adminCLI(t *testing.T, dsn string, words ...string) (int, string) {
	t.Helper()
	return adminCLIWith(t, dsn, "", words...)
}

func adminCLIWith(t *testing.T, dsn, stdin string, words ...string) (int, string) {
	t.Helper()
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
	useSQL(a)
	var out strings.Builder
	code := a.runCLI(append([]string{"admin"}, words...), cliIO{in: strings.NewReader(stdin), out: &out, err: &out})
	return code, out.String()
}

func stopUsers(u userApp) {
	u.ts.Close()
	u.stopModules()
}

func TestTheCLIDisableMFARemovesPasskeysToo(t *testing.T) {
	masterKey(t)
	t.Setenv("SCORIX_WEB_PASSKEYS", "1")
	t.Setenv("SCORIX_WEB_ORIGIN", "https://app.example")
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	usr, _ := u.person(t, "ana")
	if err := u.web().stores.Passkeys.Put(context.Background(), identity.Passkey{UserID: usr.ID, CredentialID: []byte("cred"), PublicKey: []byte("key"), Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	stopUsers(u)
	if code, out := adminCLI(t, dsn, "disable-mfa", "ana"); code != app.ExitOK {
		t.Fatalf("disable-mfa of a passkey-only user: %d %s", code, out)
	}
	if code, out := adminCLI(t, dsn, "disable-mfa", "ana"); code != app.ExitNotFound {
		t.Fatalf("disable-mfa left the passkey: %d %s", code, out)
	}
}

func TestTheCLIListMarksDisabledAndExpiredAccountsAndRestoresThem(t *testing.T) {
	masterKey(t)
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	u.admin(t, "root")
	ctx := context.Background()
	dir := u.web().login.Accounts().Directory
	ana, _ := u.person(t, "ana")
	bob, _ := u.person(t, "bob")
	past := time.Now().Add(-time.Hour)
	ana.Disabled, bob.ExpiresAt = true, &past
	for _, x := range []identity.User{ana, bob} {
		if err := dir.Update(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	stopUsers(u)
	_, out := adminCLI(t, dsn, "list")
	if !lineHas(out, "ana", "disabled") || !lineHas(out, "bob", "expired") {
		t.Fatalf("list does not mark the disabled and expired accounts:\n%s", out)
	}
	for _, words := range [][]string{{"enable", "ana"}, {"unexpire", "bob"}, {"grant-admin", "bob"}} {
		if code, out := adminCLI(t, dsn, words...); code != app.ExitOK {
			t.Fatalf("%v: %d %s", words, code, out)
		}
	}
	_, out = adminCLI(t, dsn, "list")
	if !lineHas(out, "ana", "active") || !lineHas(out, "bob", "active") || !lineHas(out, "bob", "admin") {
		t.Fatalf("enable, unexpire and grant-admin did not restore the accounts:\n%s", out)
	}
}

func lineHas(out, login, word string) bool {
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == login && strings.Contains(line, word) {
			return true
		}
	}
	return false
}

func TestTheCLIRevokeAllRestampsEveryUserAndRevokesTheirTokens(t *testing.T) {
	masterKey(t)
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	ana, asAna := u.person(t, "ana", "admin")
	if _, err := u.call(asAna, "sys:auth:tokens:create", map[string]any{"name": "ci"}); err != nil {
		t.Fatal(err)
	}
	stopUsers(u)
	if code, out := adminCLI(t, dsn, "revoke-all", "--all"); code != app.ExitOK || !strings.Contains(out, "revoked 1 access tokens") {
		t.Fatalf("revoke-all --all: %d %s", code, out)
	}
	again := bootUsers(t, dsn)
	ctx := context.Background()
	if left, err := again.web().stores.Tokens.Tokens(ctx, ana.ID); err != nil || len(left) != 0 {
		t.Fatalf("tokens left after revoke-all: %v %v", left, err)
	}
	if now, err := again.web().login.Accounts().Directory.Get(ctx, ana.ID); err != nil || now.Stamp == ana.Stamp {
		t.Fatalf("revoke-all kept the stamp every session of ana carries: %v", err)
	}
}

type flakyTokens struct {
	identity.TokenStore
	fail string
}

func (f flakyTokens) DeleteTokens(ctx context.Context, userID string) (int, error) {
	if userID == f.fail {
		return 0, errors.New("the token store went away")
	}
	return f.TokenStore.DeleteTokens(ctx, userID)
}

type deletedWhileListed struct {
	identity.AccountStore
	gone string
}

func (d deletedWhileListed) List(ctx context.Context, q identity.UserQuery) ([]identity.User, string, error) {
	list, next, err := d.AccountStore.List(ctx, q)
	return list, next, errors.Join(err, d.Delete(ctx, d.gone))
}

func TestRevokeAllGoesOnPastADeletedUserAndAFailureAndReportsBoth(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	ids := map[string]string{}
	for _, login := range []string{"ana", "bo", "cy", "dee"} {
		x, _ := u.person(t, login, "operator")
		ids[login] = x.ID
	}
	before := map[string]string{}
	acc := u.web().login.Accounts()
	for login, id := range ids {
		x, err := acc.Directory.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		before[login] = x.Stamp
	}
	dir := acc.Directory
	acc.Directory = deletedWhileListed{dir, ids["ana"]}
	acc.Stores.Tokens = flakyTokens{acc.Stores.Tokens, ids["bo"]}
	var out, errs strings.Builder
	err := u.adminRevokeAll(t.Context(), acc, "--all", app.AdminIO{Out: &out, Err: &errs}, &adminTarget{})
	if err == nil || !strings.Contains(out.String(), "of 2 users") || !strings.Contains(out.String(), "1 users were deleted meanwhile, 1 failed") || !strings.Contains(errs.String(), "bo:") {
		t.Fatalf("revoke-all = %v\n%s%s", err, out.String(), errs.String())
	}
	for _, login := range []string{"cy", "dee"} {
		if x, err := dir.Get(t.Context(), ids[login]); err != nil || x.Stamp == before[login] {
			t.Errorf("%s after the failed user kept its sessions: %v", login, err)
		}
	}
}

func TestAdminResetOnStartNeedsLocalSignInALoginAndAPasswordFile(t *testing.T) {
	env := map[string]string{"SCORIX_WEB_ADMIN_RESET": "1", "SCORIX_WEB_LOCAL": "1"}
	if _, err := webAuthFrom(func(k string) string { return env[k] }, nil); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_ADMIN_RESET") {
		t.Fatalf("SCORIX_WEB_ADMIN_RESET without a login: %v", err)
	}
	env["SCORIX_WEB_ADMIN_LOGIN"], env["SCORIX_WEB_ADMIN_PASSWORD_FILE"] = "root", "/run/secrets/pw"
	if c, err := webAuthFrom(func(k string) string { return env[k] }, nil); err != nil || !c.AdminReset {
		t.Fatalf("SCORIX_WEB_ADMIN_RESET with a login: %+v %v", c.AdminReset, err)
	}
}

func TestTheCLIRescuesAUserWhoHoldsARoleBelowAdmin(t *testing.T) {
	masterKey(t)
	t.Setenv("SCORIX_WEB_PASSKEYS", "1")
	t.Setenv("SCORIX_WEB_ORIGIN", "https://app.example")
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	u.admin(t, "root")
	op, _ := u.person(t, "op", "operator")
	ctx := context.Background()
	dir := u.web().login.Accounts().Directory
	op, err := dir.Get(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	op.Disabled, op.ExpiresAt = true, &past
	if err := dir.Update(ctx, op); err != nil {
		t.Fatal(err)
	}
	if err := u.web().stores.Passkeys.Put(ctx, identity.Passkey{UserID: op.ID, CredentialID: []byte("cred"), PublicKey: []byte("key"), Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	stopUsers(u)
	for _, words := range [][]string{{"disable-mfa", "op"}, {"enable", "op"}, {"unexpire", "op"}, {"revoke-all", "op"}, {"revoke-all", "--all"}, {"reset-password", "op"}} {
		if code, out := adminCLIWith(t, dsn, strongPassword+" again\n", words...); code != app.ExitOK {
			t.Fatalf("%v on a user holding operator: %d %s", words, code, out)
		}
	}
	if _, out := adminCLI(t, dsn, "list"); !lineHas(out, "op", "active") {
		t.Fatalf("the rescued operator is not active again:\n%s", out)
	}
}

func TestEveryCLIVerbThatChangesStateLeavesAnAuditRowNamingItsTarget(t *testing.T) {
	masterKey(t)
	t.Setenv("SCORIX_WEB_PASSKEYS", "1")
	t.Setenv("SCORIX_WEB_ORIGIN", "https://app.example")
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	ctx := context.Background()
	acc := u.web().login.Accounts()
	ana, _ := u.person(t, "ana", "operator")
	bot, err := acc.Create(ctx, identity.User{Login: "bot", Kind: identity.Service}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.web().stores.Passkeys.Put(ctx, identity.Passkey{UserID: ana.ID, CredentialID: []byte("cred"), PublicKey: []byte("key"), Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	stopUsers(u)
	verbs := []struct {
		words  []string
		target string
	}{
		{[]string{"create", "root"}, ""},
		{[]string{"enable", "ana"}, ana.ID},
		{[]string{"unexpire", "ana"}, ana.ID},
		{[]string{"grant-admin", "ana"}, ana.ID},
		{[]string{"create-token", "bot", "ci"}, bot.ID},
		{[]string{"disable-mfa", "ana"}, ana.ID},
		{[]string{"reset-password", "ana"}, ana.ID},
		{[]string{"revoke-all", "ana"}, ana.ID},
		{[]string{"revoke-all", "--all"}, ""},
	}
	for _, v := range verbs {
		if code, out := adminCLIWith(t, dsn, strongPassword+" again\n", v.words...); code != app.ExitOK {
			t.Fatalf("%v: %d %s", v.words, code, out)
		}
	}
	fresh := make([]byte, 32)
	fresh[0] = 1
	if code, out := adminCLIWith(t, dsn, base64.StdEncoding.EncodeToString(fresh)+"\n", "rotate-master-key"); code != app.ExitOK {
		t.Fatalf("rotate-master-key: %d %s", code, out)
	}
	t.Setenv("SCORIX_MASTER_KEY", base64.StdEncoding.EncodeToString(fresh))
	log := bootUsers(t, dsn).web().auditLog
	for _, v := range append(verbs, struct {
		words  []string
		target string
	}{[]string{"rotate-master-key"}, ""}) {
		rows, _, err := log.List(ctx, identity.AuditQuery{Procedure: "admin:" + v.words[0], Limit: 50})
		if err != nil || len(rows) == 0 {
			t.Fatalf("admin %s left no audit row: %v", v.words[0], err)
		}
		if v.words[0] != "revoke-all" && len(rows) != 1 {
			t.Errorf("admin %s left %d audit rows, want 1", v.words[0], len(rows))
		}
		r := rows[0]
		if r.Via != string(kernel.ViaCLI) || r.ActorID == "" || r.ErrorCode != "" {
			t.Errorf("admin %s: the row does not say an operator at the device did it: %+v", v.words[0], r)
		}
		named := slices.ContainsFunc(rows, func(r identity.AuditRecord) bool {
			return r.TargetID == v.target && r.TargetKind == identity.AuditTargetUser
		})
		if v.target != "" && !named {
			t.Errorf("admin %v: no row names the target user:%s: %+v", v.words, v.target, rows)
		}
	}
	rows, _, _ := log.List(ctx, identity.AuditQuery{Procedure: "admin:create", Limit: 1})
	if len(rows) == 0 || rows[0].TargetID == "" || rows[0].TargetLogin != "root" {
		t.Errorf("admin create does not name the administrator it made: %+v", rows)
	}
}

func TestAnAdminResetOnStartRevokesTokensAndItsAuditRowNamesTheAdmin(t *testing.T) {
	masterKey(t)
	dsn := filepath.Join(t.TempDir(), "app.db")
	u := bootUsers(t, dsn)
	root, asRoot := u.person(t, "root", "admin")
	u.must(t, asRoot, "sys:auth:tokens:create", map[string]any{"name": "ci"})
	stopUsers(u)
	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte(strongPassword+" again"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCORIX_WEB_ADMIN_RESET", "1")
	t.Setenv("SCORIX_WEB_ADMIN_LOGIN", "root")
	t.Setenv("SCORIX_WEB_ADMIN_PASSWORD_FILE", file)
	again := bootUsers(t, dsn)
	again.announceFirstAdmin("127.0.0.1:0")
	if left, err := again.web().stores.Tokens.Tokens(t.Context(), root.ID); err != nil || len(left) != 0 {
		t.Fatalf("tokens left after the reset: %v %v", left, err)
	}
	rows, _, err := again.web().auditLog.List(t.Context(), identity.AuditQuery{Procedure: "admin:reset", Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].TargetID != root.ID || rows[0].TargetLogin != "root" {
		t.Fatalf("the reset's audit rows = %+v, %v; want one naming root", rows, err)
	}
}
