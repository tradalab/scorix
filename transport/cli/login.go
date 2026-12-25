package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tradalab/scorix/internal/filelock"
	"github.com/tradalab/scorix/oauth"
)

// Sealer encrypts what login keeps on disk; *secrets.Store from secrets.OpenFromEnv is one.
type Sealer interface {
	EncryptString(plain string) (string, error)
	DecryptString(sealed string) (string, error)
}

// Login turns on the login, logout and whoami commands. Tokens are sealed with Seal in
// Dir/credentials.json, default the user config dir, one entry per --profile.
type Login struct {
	Issuer   string
	ClientID string
	Scopes   []string
	HTTP     *http.Client
	Dir      string
	Seal     Sealer
	Open     func(url string) error
}

type credential struct {
	Issuer  string    `json:"issuer,omitempty"`
	Subject string    `json:"subject,omitempty"`
	Access  string    `json:"access"`
	Refresh string    `json:"refresh,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
	Pasted  bool      `json:"pasted,omitempty"`
}

type auth struct {
	Login
	program string
	mu      sync.Mutex
	tokMu   sync.Mutex
	client  *oauth.Client
	profile string
}

// WithLogin turns on login, logout and whoami; pass Header to connect.ConnOptions so calls carry
// the profile's token.
func (m *Mux) WithLogin(l Login) *Mux {
	if l.Scopes == nil {
		l.Scopes = []string{"openid", "offline_access"}
	}
	if l.HTTP == nil {
		l.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	m.auth = &auth{Login: l, program: m.name, profile: "default"}
	return m
}

// Header sets Authorization from the active profile, refreshing an expired token first; with no
// login it adds nothing and the server answers unauthenticated.
func (m *Mux) Header(ctx context.Context, h http.Header) {
	if m.auth == nil || h.Get("Authorization") != "" {
		return
	}
	if tok, err := m.auth.token(ctx); err == nil && tok != "" {
		h.Set("Authorization", "Bearer "+tok)
	}
}

func (a *auth) path() (string, error) {
	dir := a.Dir
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, a.program)
	}
	return filepath.Join(dir, "credentials.json"), nil
}

func (a *auth) sealer() (Sealer, error) {
	if a.Seal == nil {
		return nil, errors.New("tokens are never kept unsealed, and this program set no Login.Seal")
	}
	return a.Seal, nil
}

func (a *auth) readAll() (map[string]credential, error) {
	p, err := a.path()
	if err != nil {
		return nil, err
	}
	all := map[string]credential{}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	return all, json.Unmarshal(data, &all)
}

func (a *auth) writeAll(all map[string]credential) error {
	p, err := a.path()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (a *auth) get() (credential, bool, error) {
	all, err := a.readAll()
	if err != nil {
		return credential{}, false, err
	}
	c, ok := all[a.profile]
	if !ok {
		return c, false, nil
	}
	s, err := a.sealer()
	if err != nil {
		return c, false, err
	}
	for _, f := range []*string{&c.Access, &c.Refresh} {
		if *f == "" {
			continue
		}
		if *f, err = s.DecryptString(*f); err != nil {
			return c, false, err
		}
	}
	return c, true, nil
}

func (a *auth) alone(ctx context.Context, change func() error) error {
	p, err := a.path()
	if err != nil {
		return err
	}
	release, err := filelock.Acquire(ctx, p)
	if err != nil {
		return err
	}
	defer release()
	return change()
}

func (a *auth) put(c credential) error {
	s, err := a.sealer()
	if err != nil {
		return err
	}
	for _, f := range []*string{&c.Access, &c.Refresh} {
		if *f == "" {
			continue
		}
		if *f, err = s.EncryptString(*f); err != nil {
			return err
		}
	}
	all, err := a.readAll()
	if err != nil {
		return err
	}
	all[a.profile] = c
	return a.writeAll(all)
}

func (a *auth) forget() error {
	all, err := a.readAll()
	if err != nil {
		return err
	}
	delete(all, a.profile)
	return a.writeAll(all)
}

func (a *auth) oauthClient(ctx context.Context) (*oauth.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client != nil {
		return a.client, nil
	}
	if a.Issuer == "" || a.ClientID == "" {
		return nil, errors.New("this program has no issuer to sign in with; use login --token-stdin")
	}
	p, err := oauth.Discover(ctx, a.HTTP, a.Issuer)
	if err != nil {
		return nil, err
	}
	a.client = &oauth.Client{Provider: p, ClientID: a.ClientID, Scopes: a.Scopes, HTTP: a.HTTP}
	return a.client, nil
}

func (a *auth) token(ctx context.Context) (string, error) {
	a.tokMu.Lock()
	defer a.tokMu.Unlock()
	c, ok, err := a.get()
	if err != nil || !ok {
		return "", err
	}
	if c.usable() {
		return c.Access, nil
	}
	var tok string
	err = a.alone(ctx, func() error {
		tok, err = a.refresh(ctx)
		return err
	})
	return tok, err
}

func (c credential) usable() bool {
	return c.Pasted || c.Expires.IsZero() || time.Until(c.Expires) > 10*time.Second || c.Refresh == ""
}

func (a *auth) refresh(ctx context.Context) (string, error) {
	c, ok, err := a.get()
	if err != nil || !ok {
		return "", err
	}
	if c.usable() {
		return c.Access, nil
	}
	cl, err := a.oauthClient(ctx)
	if err != nil {
		return "", err
	}
	fresh, err := cl.Refresh(ctx, c.Refresh, c.Subject)
	if err != nil {
		return "", err
	}
	c.Access, c.Expires = fresh.AccessToken, fresh.Expiry
	if fresh.RefreshToken != "" {
		c.Refresh = fresh.RefreshToken
	}
	return fresh.AccessToken, a.put(c)
}

func (m *Mux) takeProfile(args []string) ([]string, error) {
	if m.auth == nil {
		return args, nil
	}
	for len(args) > 0 && args[0] == "--profile" {
		if len(args) == 1 {
			return nil, errors.New("--profile needs a name")
		}
		m.auth.profile, args = args[1], args[2:]
	}
	if len(args) > 0 && (args[0] == "login" || args[0] == "logout" || args[0] == "whoami") {
		for i := 1; i < len(args); i++ {
			if args[i] != "--profile" {
				continue
			}
			if i+1 == len(args) {
				return nil, errors.New("--profile needs a name")
			}
			m.auth.profile = args[i+1]
			args = append(args[:i:i], args[i+2:]...)
			i--
		}
	}
	return args, nil
}

func (m *Mux) builtin(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
	if m.auth == nil || len(args) == 0 || args[0] != "login" && args[0] != "logout" && args[0] != "whoami" {
		return 0, false
	}
	a := m.auth
	var browser, pasted bool
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--browser":
			browser = true
		case "--token-stdin":
			pasted = true
		default:
			_, _ = fmt.Fprintf(stderr, "error: %s takes --profile, and login also --browser or --token-stdin; not %q\n", args[0], rest[i])
			return ExitUsage, true
		}
	}
	if args[0] != "login" && (browser || pasted) || browser && pasted {
		_, _ = fmt.Fprintf(stderr, "error: --browser and --token-stdin are ways to login, and only one at a time\n")
		return ExitUsage, true
	}
	var err error
	switch args[0] {
	case "login":
		err = a.login(ctx, browser, pasted, stdin, stderr)
	case "logout":
		err = a.logout(ctx)
	case "whoami":
		err = a.whoami(stdout)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %s: %v\n", args[0], err)
		return ExitDenied, true
	}
	return ExitOK, true
}

func (a *auth) login(ctx context.Context, browser, pasted bool, stdin io.Reader, stderr io.Writer) error {
	if pasted {
		line, err := bufio.NewReader(stdin).ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return errors.Join(errors.New("no token on stdin"), err)
		}
		return a.alone(ctx, func() error { return a.put(credential{Access: line, Pasted: true}) })
	}
	cl, err := a.oauthClient(ctx)
	if err != nil {
		return err
	}
	var tok *oauth.Tokens
	if browser {
		open := a.Open
		if open == nil {
			open = func(u string) error {
				_, _ = fmt.Fprintf(stderr, "Opening %s\n", u)
				return openBrowser(u)
			}
		}
		tok, err = cl.Loopback(ctx, open)
	} else {
		tok, err = cl.Device(ctx, func(d oauth.DeviceCode) {
			_, _ = fmt.Fprintf(stderr, "Open %s and enter the code %s\n", d.VerificationURI, d.UserCode)
		})
	}
	if err != nil {
		return err
	}
	c := credential{Issuer: cl.Provider.Issuer, Subject: tok.Subject(), Access: tok.AccessToken, Refresh: tok.RefreshToken, Expires: tok.Expiry}
	if err := a.alone(ctx, func() error { return a.put(c) }); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "Signed in as %s (profile %s)\n", cmp.Or(tok.Subject(), "an unnamed account"), a.profile)
	return nil
}

func (a *auth) logout(ctx context.Context) error {
	return a.alone(ctx, func() error {
		c, ok, err := a.get()
		if err != nil || !ok {
			return err
		}
		if c.Refresh != "" {
			if cl, err := a.oauthClient(ctx); err == nil {
				_ = cl.Revoke(ctx, c.Refresh, "refresh_token")
			}
		}
		return a.forget()
	})
}

func (a *auth) whoami(stdout io.Writer) error {
	c, ok, err := a.get()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("profile %s is not signed in; run login", a.profile)
	}
	out := map[string]any{"profile": a.profile, "issuer": c.Issuer, "subject": c.Subject, "pasted": c.Pasted}
	if !c.Expires.IsZero() {
		out["expires"] = c.Expires.UTC().Format(time.RFC3339)
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", b)
	return err
}

func openBrowser(u string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", u).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	}
	return exec.Command("xdg-open", u).Start()
}
