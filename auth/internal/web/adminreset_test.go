package web

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

func TestAdminResetReenablesAndRepasswordsTheBreakGlassAdminOrRecreatesIt(t *testing.T) {
	ctx := context.Background()
	s := localSite(t, Options{})
	root := s.user(t, identity.User{Login: "root"}, goodPassword, testAdminRole)
	root.Disabled, root.ExpiresAt = true, new(time.Now().Add(-time.Hour))
	if err := s.dir.Update(ctx, root); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "pw")
	fresh := goodPassword + "-fresh"
	if err := os.WriteFile(file, []byte(fresh+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, created, err := s.srv.ResetAdmin(ctx, "root", file); err != nil || created || u.ID != root.ID {
		t.Fatalf("reset an existing admin: %s created=%v %v", u.ID, created, err)
	}
	got, err := s.dir.Get(ctx, root.ID)
	if err != nil || got.Disabled || got.ExpiresAt != nil || !s.holdsAdmin(got) {
		t.Fatalf("after the reset root = %+v, admin %v, %v", got, s.holdsAdmin(got), err)
	}
	if code, page := s.signIn(t, browserFor(t), "root", fresh, "/"); code != 200 || !strings.HasPrefix(page, root.ID+" ") {
		t.Fatalf("root cannot sign in with the password file: %d %s", code, page)
	}
	if _, created, err := s.srv.ResetAdmin(ctx, "rescue", file); err != nil || !created {
		t.Fatalf("a missing break-glass admin: created=%v %v", created, err)
	}
}
