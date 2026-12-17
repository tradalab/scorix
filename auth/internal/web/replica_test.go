package web

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/identity/sqlstore"
)

func sharedPending(t *testing.T) func() *sqlstore.Pending {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.dat") + "?_pragma=busy_timeout(5000)"
	open := func() *sqlstore.Pending {
		db, err := sqlx.Connect("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return sqlstore.NewPending(db, nil)
	}
	first := open()
	if err := sqlstore.Migrate(context.Background(), first.DB, "sqlite"); err != nil {
		t.Fatal(err)
	}
	return open
}

func TestAnOIDCSignInBegunOnOneReplicaFinishesOnAnother(t *testing.T) {
	p := newIdP(t)
	open := sharedPending(t)
	one := newSite(t, Options{Providers: []Provider{p.provider()}, Pending: open()})
	two := newSite(t, Options{Providers: []Provider{p.provider()}, Pending: open()})
	b := browserFor(t)
	b.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == "/auth/callback" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	res, err := b.Get(one.URL + "/auth/login?next=/keys")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	callback := res.Header.Get("Location")
	if !strings.HasPrefix(callback, one.URL+"/auth/callback") {
		t.Fatalf("the provider sent the browser to %q", callback)
	}
	b.CheckRedirect = nil
	elsewhere := two.URL + strings.TrimPrefix(callback, one.URL)
	if code, got := read(t)(b.Get(elsewhere)); code != http.StatusOK || !strings.HasPrefix(got, "ana@example.com ") {
		t.Fatalf("the second replica: %d %q", code, got)
	}
	if code, _ := read(t)(b.Get(callback)); code != http.StatusBadRequest {
		t.Fatalf("the first replica finished the same sign-in again: %d", code)
	}
}

func TestTheSetupLinkLoggedByOneReplicaWorksOnAnother(t *testing.T) {
	open := sharedPending(t)
	dir := memory.NewUsers()
	one := newSite(t, Options{Local: true, Directory: dir, Pending: open()})
	two := newSite(t, Options{Local: true, Directory: dir, Pending: open()})
	link, err := one.srv.FirstAdmin(context.Background(), "", "")
	token, ok := strings.CutPrefix(link, "/auth/setup#")
	if err != nil || !ok {
		t.Fatalf("%q %v", link, err)
	}
	form := url.Values{"token": {token}, "login": {"root"}, "password": {goodPassword}, "repeat": {goodPassword}}
	if code, got := two.post(t, browserFor(t), "/auth/setup", form); code != http.StatusOK {
		t.Fatalf("the other replica: %d %q", code, got)
	}
	if code, _ := one.post(t, browserFor(t), "/auth/setup", form); code != http.StatusForbidden {
		t.Fatalf("the link worked again on the replica that logged it: %d", code)
	}
}
