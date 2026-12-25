package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/oauth"
	"github.com/tradalab/scorix/secrets"
)

type issuer struct {
	*httptest.Server
	mu      sync.Mutex
	serial  int
	expires int
	issued  []string
	revoked []string
	spent   map[string]bool
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	p := &issuer{expires: 300, spent: map[string]bool{}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(oauth.Provider{Issuer: p.URL, AuthURL: p.URL + "/authorize", TokenURL: p.URL + "/token", DeviceURL: p.URL + "/device", RevocationURL: p.URL + "/revoke"})
		case "/device":
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dev", "user_code": "WDJB-MJHT", "verification_uri": p.URL + "/activate", "interval": 1, "expires_in": 60})
		case "/token":
			_ = r.ParseForm()
			if old := r.Form.Get("refresh_token"); old != "" {
				if p.spent[old] {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				p.spent[old] = true
			}
			p.serial++
			access, refresh := fmt.Sprintf("access-%d", p.serial), fmt.Sprintf("refresh-%d", p.serial)
			p.issued = append(p.issued, access, refresh)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": p.expires, "refresh_token": refresh})
		case "/revoke":
			_ = r.ParseForm()
			p.revoked = append(p.revoked, r.Form.Get("token"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func loginMux(t *testing.T, p *issuer) (*Mux, string) {
	t.Helper()
	seal, err := secrets.NewWithKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return NewMux("probe").WithLogin(Login{Issuer: p.URL, ClientID: "cli", HTTP: p.Client(), Dir: dir, Seal: seal}), dir
}

func bearer(m *Mux) string {
	h := http.Header{}
	m.Header(context.Background(), h)
	return h.Get("Authorization")
}

func TestLoginUsesTheDeviceGrantAndWhoamiNeverPrintsAToken(t *testing.T) {
	p := newIssuer(t)
	m, dir := loginMux(t, p)
	r := run(m, "", "login")
	if r.code != ExitOK || !strings.Contains(r.errOut, "WDJB-MJHT") {
		t.Fatalf("login: %+v", r)
	}
	if got := bearer(m); got != "Bearer access-1" {
		t.Fatalf("calls carry %q", got)
	}
	who := run(m, "", "whoami")
	disk, err := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range p.issued {
		for where, text := range map[string]string{"whoami": who.out + who.errOut, "credentials.json": string(disk)} {
			if strings.Contains(text, tok) {
				t.Fatalf("%s shows %q: %s", where, tok, text)
			}
		}
	}
	if who.code != ExitOK || !strings.Contains(who.out, `"profile": "default"`) {
		t.Fatalf("whoami: %+v", who)
	}
}

func TestAnExpiredTokenIsRefreshedAndTheRotatedRefreshTokenKept(t *testing.T) {
	p := newIssuer(t)
	p.expires = 1
	m, _ := loginMux(t, p)
	if r := run(m, "", "login"); r.code != ExitOK {
		t.Fatalf("login: %+v", r)
	}
	if got := bearer(m); got != "Bearer access-2" {
		t.Fatalf("an expiring token was not refreshed: %q", got)
	}
	c, _, err := m.auth.get()
	if err != nil || c.Refresh != "refresh-2" {
		t.Fatalf("kept refresh %q (%v)", c.Refresh, err)
	}
}

func TestTwoProgramsRefreshingAtOnceSpendTheRefreshTokenOnce(t *testing.T) {
	p := newIssuer(t)
	p.expires = 1
	m, dir := loginMux(t, p)
	if r := run(m, "", "login"); r.code != ExitOK {
		t.Fatalf("login: %+v", r)
	}
	p.mu.Lock()
	p.expires = 300
	p.mu.Unlock()
	got := make([]string, 8)
	var wg sync.WaitGroup
	for i := range got {
		other := NewMux("probe").WithLogin(Login{Issuer: p.URL, ClientID: "cli", HTTP: p.Client(), Dir: dir, Seal: m.auth.Seal})
		wg.Go(func() { got[i] = bearer(other) })
	}
	wg.Wait()
	for i, tok := range got {
		if tok != "Bearer access-2" {
			t.Errorf("program %d carries %q, want the one refreshed token", i, tok)
		}
	}
}

func TestAPastedTokenIsUsedAsIsAndProfilesAreSeparate(t *testing.T) {
	p := newIssuer(t)
	m, _ := loginMux(t, p)
	if r := run(m, "pat-123\n", "--profile", "ci", "login", "--token-stdin"); r.code != ExitOK {
		t.Fatalf("login --token-stdin: %+v", r)
	}
	if got := bearer(m); got != "Bearer pat-123" {
		t.Fatalf("calls carry %q", got)
	}
	if r := run(m, "", "whoami"); r.code != ExitOK || strings.Contains(r.out, "pat-123") || !strings.Contains(r.out, `"pasted": true`) {
		t.Fatalf("whoami: %+v", r)
	}
	if r := run(m, "", "whoami", "--profile", "default"); r.code != ExitDenied {
		t.Fatalf("the default profile is signed in too: %+v", r)
	}
	if got := bearer(m); got != "" {
		t.Fatalf("the default profile carries %q", got)
	}
}

func TestLogoutRevokesAndForgetsTheProfile(t *testing.T) {
	p := newIssuer(t)
	m, _ := loginMux(t, p)
	if r := run(m, "", "login"); r.code != ExitOK {
		t.Fatalf("login: %+v", r)
	}
	if r := run(m, "", "logout"); r.code != ExitOK {
		t.Fatalf("logout: %+v", r)
	}
	if len(p.revoked) != 1 || p.revoked[0] != "refresh-1" || bearer(m) != "" {
		t.Fatalf("revoked %v, still carrying %q", p.revoked, bearer(m))
	}
}

func TestLogoutDuringAnotherProgramsRefreshRevokesTheRotatedToken(t *testing.T) {
	p := newIssuer(t)
	p.expires = 1
	m, dir := loginMux(t, p)
	if r := run(m, "", "login"); r.code != ExitOK {
		t.Fatalf("login: %+v", r)
	}
	other := NewMux("probe").WithLogin(Login{Issuer: p.URL, ClientID: "cli", HTTP: p.Client(), Dir: dir, Seal: m.auth.Seal})
	done := make(chan result, 1)
	if err := other.auth.alone(t.Context(), func() error {
		go func() { done <- run(m, "", "logout") }()
		time.Sleep(100 * time.Millisecond)
		_, err := other.auth.refresh(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.code != ExitOK {
		t.Fatalf("logout: %+v", r)
	}
	if !slices.Equal(p.revoked, []string{"refresh-2"}) || bearer(m) != "" {
		t.Fatalf("revoked %v, want the token the refresh left in the file; still carrying %q", p.revoked, bearer(m))
	}
}

func TestLoginFlagsAreCheckedAndAbsentWithoutWithLogin(t *testing.T) {
	p := newIssuer(t)
	m, _ := loginMux(t, p)
	for _, args := range [][]string{{"login", "--browser", "--token-stdin"}, {"whoami", "--browser"}, {"login", "--nope"}, {"--profile"}} {
		if r := run(m, "", args...); r.code != ExitUsage {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	if r := run(m, "", "login", "--token-stdin"); r.code != ExitDenied {
		t.Fatalf("an empty stdin logged in: %+v", r)
	}
	if r := run(NewMux("plain"), "", "whoami"); strings.Contains(r.out, "login") || strings.Contains(r.errOut, "signed in") {
		t.Fatalf("whoami ran without WithLogin: %+v", r)
	}
	if r := run(m, "", "help"); !strings.Contains(r.out, "login [--browser | --token-stdin]") {
		t.Fatalf("help hides login: %+v", r)
	}
}
