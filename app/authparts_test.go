package app

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/tradalab/scorix/kernel"
)

type minimalAuth struct {
	version int
	fresh   bool
	env     []string
}

func (m *minimalAuth) SeamVersion() int                               { return m.version }
func (m *minimalAuth) Attach(*App, AuthHost) error                    { return nil }
func (m *minimalAuth) Prepare() (bool, bool, error)                   { return true, false, nil }
func (m *minimalAuth) Open(context.Context, bool) (AuthzParts, error) { return AuthzParts{}, nil }
func (m *minimalAuth) Close()                                         {}
func (m *minimalAuth) Caller(r *http.Request) (context.Context, bool, error) {
	return kernel.WithPrincipal(r.Context(), someone), m.fresh && r.URL.Query().Has("once"), nil
}

type envAuth struct{ minimalAuth }

func (e *envAuth) EnvNames() []string { return e.env }

func minimalApp(t *testing.T, x Auth) (*App, *httptest.Server) {
	t.Helper()
	a, err := New(Options{URL: "scorix://app/index.html", Auth: x})
	if err != nil {
		t.Fatal(err)
	}
	a.Serve("scorix", fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	ts := httptest.NewServer(a.Handler())
	t.Cleanup(func() {
		ts.Close()
		a.stopModules()
	})
	return a, ts
}

func status(t *testing.T, url string) int {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

func TestAnAuthWithOnlyTheRequiredMethodsRunsWebModeAndRefusesWhatItLacks(t *testing.T) {
	a, ts := minimalApp(t, &minimalAuth{version: AuthSeamVersion, fresh: true})
	if err := a.authFailure(); err != nil {
		t.Fatal(err)
	}
	if code := status(t, ts.URL+"/"); code != http.StatusOK {
		t.Fatalf("a page: %d", code)
	}
	if code := status(t, ts.URL+"/?once=1"); code != http.StatusInternalServerError {
		t.Fatalf("a one-time credential with no AuthSessions: %d, want 500", code)
	}
	var out, errb bytes.Buffer
	if code := a.runAdmin([]string{"list"}, cliIO{out: &out, err: &errb}); code != ExitUnavailable || !strings.Contains(errb.String(), "scorix/auth") {
		t.Fatalf("admin with no AuthAdmin: %d %q", code, errb.String())
	}
}

func TestAnAuthWrittenForAnotherSeamVersionIsRefused(t *testing.T) {
	_, err := New(Options{URL: "scorix://app/index.html", Auth: &minimalAuth{version: AuthSeamVersion - 1}})
	if err == nil || !strings.Contains(err.Error(), "seam version") {
		t.Fatalf("an Auth of another seam version was attached: %v", err)
	}
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.UseAuth(&minimalAuth{version: AuthSeamVersion + 1})
	if err := a.prepareAuth(); err == nil || !strings.Contains(err.Error(), "seam version") {
		t.Fatalf("UseAuth took an Auth of another seam version: %v", err)
	}
}

func TestAWebVariableIsReadWhenTheAuthDeclaresItAndRefusedWhenNoOneDoes(t *testing.T) {
	t.Setenv("SCORIX_WEB_FROB", "1")
	t.Setenv("SCORIX_WEB_IDP_ACME_ISSUER", "https://idp.example")
	declared := &envAuth{minimalAuth{version: AuthSeamVersion, env: []string{"SCORIX_WEB_FROB", "SCORIX_WEB_IDP_*"}}}
	if a, _ := minimalApp(t, declared); a.authFailure() != nil {
		t.Fatalf("a variable the Auth declared stopped web mode: %v", a.authFailure())
	}
	t.Setenv("SCORIX_WEB_FROBB", "1")
	a, _ := minimalApp(t, declared)
	if err := a.authFailure(); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_FROBB") || strings.Contains(err.Error(), "SCORIX_WEB_IDP_ACME_ISSUER") {
		t.Fatalf("a variable no one reads: %v", err)
	}
}
