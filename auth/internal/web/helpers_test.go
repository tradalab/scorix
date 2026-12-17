package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/kernel"
)

type idp struct {
	*httptest.Server
	key   *ecdsa.PrivateKey
	mu    sync.Mutex
	codes map[string][2]string
	extra jwt.MapClaims
}

func newIdP(t *testing.T) *idp {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p := &idp{key: k, codes: map[string][2]string{}}
	b64 := base64.RawURLEncoding.EncodeToString
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys", "end_session_endpoint": p.URL + "/end"})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "EC", "kid": "k", "crv": "P-256", "x": b64(k.X.FillBytes(make([]byte, 32))), "y": b64(k.Y.FillBytes(make([]byte, 32)))}}})
		case "/authorize":
			q := r.URL.Query()
			code := "code-" + q.Get("state")[:6]
			p.codes[code] = [2]string{q.Get("code_challenge"), q.Get("nonce")}
			http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = r.ParseForm()
			id, secret, _ := r.BasicAuth()
			g, ok := p.codes[r.Form.Get("code")]
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if !ok || b64(sum[:]) != g[0] || id != "web" || secret != "s3cret" {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			claims := jwt.MapClaims{"nonce": g[1], "aud": "web"}
			for k, v := range p.extra {
				claims[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 300, "id_token": p.sign(t, claims)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *idp) sign(t *testing.T, extra jwt.MapClaims) string {
	t.Helper()
	c := jwt.MapClaims{"iss": p.URL, "sub": "zitadel-ana", "email": "ana@example.com", "groups": []string{"admins"}, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "amr": []string{"pwd", "mfa"}}
	for k, v := range extra {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, c)
	tok.Header["kid"] = "k"
	s, err := tok.SignedString(p.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (p *idp) provider() Provider {
	return Provider{Issuer: p.URL, ClientID: "web", ClientSecret: "s3cret", UserClaim: "email"}
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) at() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type site struct {
	*httptest.Server
	sessions *identity.Sessions
	srv      *Server
	dir      *memory.Users
	clock    *clock
}

const testAdminRole = "admin"

func newSite(t *testing.T, o Options) *site {
	t.Helper()
	c := &clock{now: time.Now()}
	s := &site{clock: c, sessions: identity.NewSessions(memory.NewSessions())}
	s.sessions.Now = c.at
	o.Sessions, o.Now = s.sessions, c.at
	if o.AdminRole == "" {
		o.AdminRole = testAdminRole
	}
	if o.Local && o.Directory == nil {
		s.dir = memory.NewUsers()
		o.Directory = s.dir
	}
	srv, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	s.srv = srv
	if o.Local {
		teams := memory.NewTeams()
		srv.AttachStores(identity.Stores{Teams: teams, Bindings: teams}, nil)
	}
	mux := http.NewServeMux()
	srv.Register(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		ctx, err := s.sessions.Authenticator(NewCookies("scorix").FromCall).Authenticate(r.Context(), kernel.Call{Header: r.Header, Secure: Secure(r)})
		if err != nil {
			http.Error(w, "nobody", http.StatusUnauthorized)
			return
		}
		p, _ := kernel.PrincipalFrom(ctx)
		info, _ := kernel.AuthInfoFrom(ctx)
		_, _ = io.WriteString(w, p.ID+" "+strings.Join(identity.GroupsFrom(ctx), ",")+" "+strings.Join(info.Amr, ",")+" "+r.URL.Path)
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *site) holdsAdmin(u identity.User) bool {
	held, err := s.srv.Accounts().Holds(context.Background(), u, testAdminRole)
	return err == nil && held
}

func (s *site) user(t *testing.T, u identity.User, pw string, roles ...string) identity.User {
	t.Helper()
	u, err := s.srv.Accounts().Create(context.Background(), u, pw, roles)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func browserFor(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func read(t *testing.T) func(*http.Response, error) (int, string) {
	return func(res *http.Response, err error) (int, string) { return body(t, res, err) }
}

func body(t *testing.T, res *http.Response, err error) (int, string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func cookie(b *http.Client, base, path, name string) string {
	u, _ := url.Parse(base + path)
	for _, c := range b.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func (s *site) post(t *testing.T, b *http.Client, page string, form url.Values) (int, string) {
	t.Helper()
	read(t)(b.Get(s.URL + page))
	form.Set("csrf", cookie(b, s.URL, "/auth/", NewCookies("scorix").name(csrfCookie)))
	req, _ := http.NewRequest("POST", s.URL+page, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", s.URL)
	return read(t)(b.Do(req))
}

func (s *site) signIn(t *testing.T, b *http.Client, user, pass, next string) (int, string) {
	t.Helper()
	return s.post(t, b, "/auth/login", url.Values{"username": {user}, "password": {pass}, "next": {next}})
}

var alertText = regexp.MustCompile(`role="alert">([^<]*)<`)

func alert(page string) string {
	m := alertText.FindStringSubmatch(page)
	if m == nil {
		return ""
	}
	return m[1]
}

func live(s *identity.Sessions, id string) bool {
	_, err := s.Get(context.Background(), id)
	return err == nil
}
