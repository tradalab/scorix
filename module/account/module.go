// Package account signs the person in to an outside issuer as a native OAuth client and lends the
// access token to http fetches for the configured resource hosts; no IPC hands a token to the page.
package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/filelock"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/module/browser"
	"github.com/tradalab/scorix/oauth"
	"github.com/tradalab/scorix/scope"
	"github.com/tradalab/scorix/secrets"
)

type Config struct {
	Issuer    string   `json:"issuer"`
	ClientID  string   `json:"client_id"`
	Scopes    []string `json:"scopes"`
	Resources []string `json:"resources"`
}

type Module struct {
	cfg       Config
	resources scope.Hosts
	path      string
	service   string
	emit      func(name string, payload any)
	open      func(ctx context.Context, url string) error
	http      *http.Client
	sealMu    sync.Mutex
	seal      *secrets.Store

	mu        sync.Mutex
	client    *oauth.Client
	saved     saved
	access    map[string]*oauth2.Token
	signInMu  sync.Mutex
	refreshMu sync.Mutex
}

type record struct {
	ID      string `json:"id"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	Name    string `json:"name,omitempty"`
	Email   string `json:"email,omitempty"`
	Refresh string `json:"refresh,omitempty"`
}

type saved struct {
	Active   string   `json:"active"`
	Accounts []record `json:"accounts"`
}

func New() *Module { return &Module{access: map[string]*oauth2.Token{}} }

func (m *Module) Name() string       { return "account" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "account" }

func (m *Module) OnLoad(ctx *module.Context) error {
	if err := ctx.Decode(&m.cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	if m.cfg.Issuer == "" || m.cfg.ClientID == "" {
		return errors.New("modules.account needs issuer and client_id")
	}
	if len(m.cfg.Scopes) == 0 {
		m.cfg.Scopes = []string{"openid", "profile", "email", "offline_access"}
	}
	if slices.Contains(m.cfg.Resources, "*") {
		return errors.New("modules.account.resources may not be \"*\": the access token would go to every host")
	}
	m.resources = scope.NewHosts("modules.account.resources", m.cfg.Resources)
	m.path = filepath.Join(ctx.DataDir, "accounts.json")
	m.service = ctx.AppIdentifier
	if m.service == "" {
		m.service = ctx.AppName
	}
	m.emit = func(name string, payload any) { _ = ctx.IPC.EmitEvent(context.Background(), name, payload) }
	m.open = browser.OpenExternal
	if m.http == nil {
		m.http = &http.Client{Timeout: 30 * time.Second}
	}
	if err := m.load(); err != nil {
		return err
	}
	module.Expose(m, "SignIn", ctx.IPC, module.AtDevice())
	module.Expose(m, "SignOut", ctx.IPC, module.AtDevice())
	module.Expose(m, "Accounts", ctx.IPC, module.AtDevice())
	module.Expose(m, "Switch", ctx.IPC, module.AtDevice())
	module.Expose(m, "UserInfo", ctx.IPC, module.AtDevice())
	return nil
}

func (m *Module) load() error {
	data, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var now saved
	if err := json.Unmarshal(data, &now); err != nil {
		return err
	}
	m.saved = now
	return nil
}

func (m *Module) alone(ctx context.Context) (release func(), err error) {
	if release, err = filelock.Acquire(ctx, m.path); err != nil {
		return nil, err
	}
	m.mu.Lock()
	err = m.load()
	m.mu.Unlock()
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (m *Module) store() error {
	data, err := json.MarshalIndent(m.saved, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func (m *Module) sealer() (*secrets.Store, error) {
	m.sealMu.Lock()
	defer m.sealMu.Unlock()
	if m.seal != nil {
		return m.seal, nil
	}
	s, err := secrets.OpenFromEnv(m.service, "SCORIX_MASTER_KEY")
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, fmt.Errorf("account: refresh tokens cannot be sealed on this machine: %w", err))
	}
	m.seal = s
	return s, nil
}

func (m *Module) oauthClient(ctx context.Context) (*oauth.Client, error) {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c != nil {
		return c, nil
	}
	p, err := oauth.Discover(ctx, m.http, m.cfg.Issuer)
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	c = &oauth.Client{Provider: p, ClientID: m.cfg.ClientID, Scopes: m.cfg.Scopes, HTTP: m.http}
	m.mu.Lock()
	if m.client == nil {
		m.client = c
	}
	c = m.client
	m.mu.Unlock()
	return c, nil
}

type SignInRequest struct {
	Mode string `json:"mode"`
}

// Account is what the page may know about a signed-in account; it never carries a token.
type Account struct {
	ID      string `json:"id"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	Name    string `json:"name,omitempty"`
	Email   string `json:"email,omitempty"`
	Active  bool   `json:"active"`
}

func (m *Module) SignIn(ctx context.Context, req SignInRequest) (*Account, error) {
	if !m.signInMu.TryLock() {
		return nil, fault.New(fault.CodeOverloaded, "a sign-in is already in progress")
	}
	defer m.signInMu.Unlock()
	c, err := m.oauthClient(ctx)
	if err != nil {
		return nil, err
	}
	var tok *oauth.Tokens
	switch req.Mode {
	case "", "browser":
		if runtime.GOOS == "android" || runtime.GOOS == "ios" {
			return nil, fault.New(fault.CodeUnavailable, "browser sign-in needs the authsession plugin on mobile; use mode device")
		}
		tok, err = c.Loopback(ctx, func(u string) error { return m.open(ctx, u) })
	case "device":
		tok, err = c.Device(ctx, func(d oauth.DeviceCode) { m.emit("deviceCode", d) })
	default:
		return nil, fault.Errorf("invalid_request", "mode %q is not browser or device", req.Mode)
	}
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnauthenticated, err)
	}
	if tok.Subject() == "" {
		return nil, fault.New(fault.CodeUnauthenticated, "the issuer returned no ID token, so there is no account to sign in")
	}
	rec := record{ID: c.Provider.Issuer + "#" + tok.Subject(), Issuer: c.Provider.Issuer, Subject: tok.Subject()}
	rec.Name, _ = tok.Claims["name"].(string)
	rec.Email, _ = tok.Claims["email"].(string)
	if tok.RefreshToken != "" {
		s, err := m.sealer()
		if err != nil {
			return nil, err
		}
		if rec.Refresh, err = s.EncryptString(tok.RefreshToken); err != nil {
			return nil, err
		}
	}
	release, err := m.alone(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	m.mu.Lock()
	i := slices.IndexFunc(m.saved.Accounts, func(r record) bool { return r.ID == rec.ID })
	if i >= 0 {
		m.saved.Accounts[i] = rec
	} else {
		m.saved.Accounts = append(m.saved.Accounts, rec)
	}
	m.saved.Active = rec.ID
	m.access[rec.ID] = tok.Token
	err = m.store()
	out := m.accountLocked(rec)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.changed()
	return &out, nil
}

type AccountRequest struct {
	ID string `json:"id"`
}

func (m *Module) SignOut(ctx context.Context, req AccountRequest) error {
	release, err := m.alone(ctx)
	if err != nil {
		return err
	}
	defer release()
	m.mu.Lock()
	id := req.ID
	if id == "" {
		id = m.saved.Active
	}
	i := slices.IndexFunc(m.saved.Accounts, func(r record) bool { return r.ID == id })
	if i < 0 {
		m.mu.Unlock()
		return nil
	}
	rec := m.saved.Accounts[i]
	m.dropLocked(id)
	err = m.store()
	m.mu.Unlock()
	release()
	if rec.Refresh != "" {
		if s, serr := m.sealer(); serr == nil {
			if plain, derr := s.DecryptString(rec.Refresh); derr == nil {
				if c, cerr := m.oauthClient(ctx); cerr == nil {
					_ = c.Revoke(ctx, plain, "refresh_token")
				}
			}
		}
	}
	m.changed()
	return err
}

func (m *Module) changed() {
	list, _ := m.Accounts(context.Background(), struct{}{})
	m.emit("changed", list)
}

func (m *Module) dropLocked(id string) {
	m.saved.Accounts = slices.DeleteFunc(m.saved.Accounts, func(r record) bool { return r.ID == id })
	delete(m.access, id)
	if m.saved.Active == id {
		m.saved.Active = ""
		if len(m.saved.Accounts) > 0 {
			m.saved.Active = m.saved.Accounts[0].ID
		}
	}
}

func (m *Module) accountLocked(r record) Account {
	return Account{ID: r.ID, Issuer: r.Issuer, Subject: r.Subject, Name: r.Name, Email: r.Email, Active: r.ID == m.saved.Active}
}

func (m *Module) Accounts(context.Context, struct{}) ([]Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Account, 0, len(m.saved.Accounts))
	for _, r := range m.saved.Accounts {
		out = append(out, m.accountLocked(r))
	}
	return out, nil
}

func (m *Module) Switch(ctx context.Context, req AccountRequest) error {
	release, err := m.alone(ctx)
	if err != nil {
		return err
	}
	defer release()
	m.mu.Lock()
	if !slices.ContainsFunc(m.saved.Accounts, func(r record) bool { return r.ID == req.ID }) {
		m.mu.Unlock()
		return fault.Errorf(fault.CodeNotFound, "no signed-in account %q", req.ID)
	}
	m.saved.Active = req.ID
	err = m.store()
	m.mu.Unlock()
	m.changed()
	return err
}

// UserInfo asks the issuer's userinfo endpoint about the active account with its access token.
func (m *Module) UserInfo(ctx context.Context, _ struct{}) (map[string]any, error) {
	c, err := m.oauthClient(ctx)
	if err != nil {
		return nil, err
	}
	if c.Provider.UserInfoURL == "" {
		return nil, fault.New(fault.CodeUnavailable, "the issuer has no userinfo endpoint")
	}
	for attempt := 0; ; attempt++ {
		tok, err := m.token(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Provider.UserInfoURL, nil)
		if err != nil {
			return nil, err
		}
		tok.SetAuthHeader(req)
		res, err := m.http.Do(req)
		if err != nil {
			return nil, fault.Wrap(fault.CodeUnavailable, err)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		_ = res.Body.Close()
		if err != nil {
			return nil, fault.Wrap(fault.CodeUnavailable, err)
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if res.StatusCode != http.StatusOK {
			return nil, fault.Errorf(fault.CodeUnavailable, "userinfo answered %d", res.StatusCode)
		}
		out := map[string]any{}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fault.Wrap(fault.CodeUnavailable, err)
		}
		return out, nil
	}
}

// ErrSignedOut is what a token is asked for when no account is signed in, or the issuer has
// refused the account's refresh token and the account was signed out.
var ErrSignedOut = fault.New(fault.CodeUnauthenticated, "no account is signed in")

func (m *Module) token(ctx context.Context, renew bool) (*oauth2.Token, error) {
	m.mu.Lock()
	id := m.saved.Active
	tok := m.access[id]
	i := slices.IndexFunc(m.saved.Accounts, func(r record) bool { return r.ID == id })
	var rec record
	if i >= 0 {
		rec = m.saved.Accounts[i]
	}
	m.mu.Unlock()
	if i < 0 {
		return nil, ErrSignedOut
	}
	if tok.Valid() && !renew {
		return tok, nil
	}
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	release, err := m.alone(ctx)
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	defer release()
	m.mu.Lock()
	cur := m.access[id]
	i = slices.IndexFunc(m.saved.Accounts, func(r record) bool { return r.ID == id })
	if i >= 0 {
		rec = m.saved.Accounts[i]
	}
	m.mu.Unlock()
	if i < 0 {
		return nil, ErrSignedOut
	}
	if cur != tok && cur.Valid() {
		return cur, nil
	}
	if rec.Refresh == "" {
		return nil, ErrSignedOut
	}
	s, err := m.sealer()
	if err != nil {
		return nil, err
	}
	plain, err := s.DecryptString(rec.Refresh)
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnauthenticated, err)
	}
	c, err := m.oauthClient(ctx)
	if err != nil {
		return nil, err
	}
	fresh, err := c.Refresh(ctx, plain, rec.Subject)
	if rerr := (*oauth2.RetrieveError)(nil); errors.As(err, &rerr) && rerr.ErrorCode == "invalid_grant" {
		m.mu.Lock()
		m.dropLocked(id)
		serr := m.store()
		m.mu.Unlock()
		m.changed()
		return nil, errors.Join(ErrSignedOut, serr)
	}
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := slices.IndexFunc(m.saved.Accounts, func(r record) bool { return r.ID == id })
	if j < 0 {
		return fresh.Token, nil
	}
	m.access[id] = fresh.Token
	if fresh.RefreshToken != "" && fresh.RefreshToken != plain {
		sealed, err := s.EncryptString(fresh.RefreshToken)
		if err != nil {
			return nil, err
		}
		m.saved.Accounts[j].Refresh = sealed
		if err := m.store(); err != nil {
			return nil, err
		}
	}
	return fresh.Token, nil
}

// Transport adds the active account's access token to requests for a modules.account.resources
// host that carry no Authorization of their own, over https or to loopback, and on a 401
// refreshes once and retries.
func (m *Module) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return roundTrip(func(req *http.Request) (*http.Response, error) {
		if !private(req.URL) || !m.resources.Allows(req.URL.Host) || req.Header.Get("Authorization") != "" {
			return base.RoundTrip(req)
		}
		res, err := m.authorized(base, req, false)
		if err != nil || res.StatusCode != http.StatusUnauthorized {
			return res, err
		}
		if req.Body != nil && req.GetBody == nil {
			return res, nil
		}
		_ = res.Body.Close()
		return m.authorized(base, req, true)
	})
}

func private(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "https" || u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
}

func (m *Module) authorized(base http.RoundTripper, req *http.Request, renew bool) (*http.Response, error) {
	tok, err := m.token(req.Context(), renew)
	if err != nil {
		return nil, err
	}
	r := req.Clone(req.Context())
	if renew && req.GetBody != nil {
		if r.Body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	tok.SetAuthHeader(r)
	return base.RoundTrip(r)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
