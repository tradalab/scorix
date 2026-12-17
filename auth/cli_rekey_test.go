package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jsqlx "github.com/jmoiron/sqlx"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
	"github.com/tradalab/scorix/secrets"
)

func newKey(t *testing.T) (string, *secrets.Store) {
	t.Helper()
	var k [32]byte
	_, _ = rand.Read(k[:])
	s, err := secrets.NewWithKey(k[:])
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k[:]), s
}

func TestRotatingTheMasterKeyReSealsEverySecretOrNoneAtAll(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "app.db")
	oldKey, oldSeal := newKey(t)
	newKeyText, newSeal := newKey(t)
	wrongKey, _ := newKey(t)
	t.Setenv("SCORIX_MASTER_KEY", oldKey)
	cli := func(stdin string, args ...string) (int, string) {
		t.Helper()
		a, err := newApp(app.Options{URL: "scorix://app/index.html"})
		if err != nil {
			t.Fatal(err)
		}
		a.SetModuleConfig("sqlx", map[string]any{"dsn": dsn})
		useSQL(a)
		var out, errb bytes.Buffer
		code := a.runCLI(args, cliIO{in: strings.NewReader(stdin), out: &out, err: &errb})
		return code, out.String() + errb.String()
	}
	if code, out := cli(strongPassword+"\n", "admin", "create", "root"); code != app.ExitOK {
		t.Fatalf("create: %d %s", code, out)
	}
	db, err := jsqlx.Connect("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	secret := []byte("12345678901234567890")
	if err := sqlstore.NewMFA(db, oldSeal).PutFactor(ctx, identity.Factor{UserID: "u1", Kind: identity.FactorTOTP, Secret: secret, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := sqlstore.NewPending(db, oldSeal).Put(ctx, identity.Pending{Kind: "local", Key: "k1", Value: []byte("step"), Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	opens := func(seal *secrets.Store) bool {
		f, err := sqlstore.NewMFA(db, seal).Factor(ctx, "u1", identity.FactorTOTP)
		return err == nil && bytes.Equal(f.Secret, secret)
	}

	t.Setenv("SCORIX_MASTER_KEY", wrongKey)
	if code, out := cli(newKeyText+"\n", "admin", "rotate-master-key"); code == app.ExitOK || !opens(oldSeal) {
		t.Fatalf("a wrong current key: %d %s, the old key still opens: %v", code, out, opens(oldSeal))
	}
	t.Setenv("SCORIX_MASTER_KEY", oldKey)
	if code, out := cli(oldKey+"\n", "admin", "rotate-master-key"); code != app.ExitUsage {
		t.Fatalf("the same key: %d %s", code, out)
	}
	code, out := cli(newKeyText+"\n", "admin", "rotate-master-key")
	if code != app.ExitOK || !strings.Contains(out, "re-sealed 2 values") {
		t.Fatalf("rotate: %d %s", code, out)
	}
	if !opens(newSeal) || opens(oldSeal) {
		t.Fatalf("after rotation: new key opens %v, old key opens %v", opens(newSeal), opens(oldSeal))
	}
	if p, err := sqlstore.NewPending(db, newSeal).Get(ctx, "local", "k1", time.Now()); err != nil || string(p.Value) != "step" {
		t.Fatalf("pending after rotation: %q %v", p.Value, err)
	}
}
