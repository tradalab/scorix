package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webreq"
)

const defaultCookieStem = "scorix"

const (
	sessionCookie = "session"
	csrfCookie    = "csrf"
	pendingCookie = "pending"
	loginCookie   = "login"
	magicCookie   = "magic"
	passkeyCookie = "passkey"
)

// Cookies names the cookies of one app: <stem>_session, __Host-<stem>_session over HTTPS,
// <stem>_csrf and the other /auth/ cookies. The zero value uses the stem "scorix".
type Cookies struct{ stem string }

// NewCookies names cookies after stem, which CheckCookieStem accepts or CookieStem made.
func NewCookies(stem string) Cookies { return Cookies{stem: stem} }

// CookieStem turns an app id or name into a cookie stem: every character outside
// A-Z a-z 0-9 . _ - becomes _, and an empty name is "scorix".
func CookieStem(app string) string {
	app = strings.TrimSpace(app)
	if app == "" {
		return defaultCookieStem
	}
	return strings.Map(func(r rune) rune {
		if stemChar(r) {
			return r
		}
		return '_'
	}, app)
}

// CheckCookieStem refuses a stem a browser would drop or misread as a cookie prefix.
func CheckCookieStem(stem string) error {
	if stem == "" {
		return errors.New("is empty")
	}
	if len(stem) > 64 {
		return errors.New("is longer than 64 characters")
	}
	if strings.HasPrefix(strings.ToLower(stem), "__host-") || strings.HasPrefix(strings.ToLower(stem), "__secure-") {
		return fmt.Errorf("%q starts with a cookie prefix; scorix adds __Host- itself", stem)
	}
	if i := strings.IndexFunc(stem, func(r rune) bool { return !stemChar(r) }); i >= 0 {
		return fmt.Errorf("%q holds %q; use A-Z a-z 0-9 . _ -", stem, stem[i:i+1])
	}
	return nil
}

func stemChar(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
}

func (c Cookies) name(kind string) string {
	if c.stem == "" {
		return defaultCookieStem + "_" + kind
	}
	return c.stem + "_" + kind
}

// Session is the name of the session cookie, __Host- prefixed when secure.
func (c Cookies) Session(secure bool) string {
	if secure {
		return "__Host-" + c.name(sessionCookie)
	}
	return c.name(sessionCookie)
}

// Secret is the session secret the Cookie header in h carries under the one name the scheme
// allows: the __Host- name over HTTPS, the plain name over HTTP. It is "" when there is none.
func (c Cookies) Secret(h http.Header, secure bool) string {
	r := http.Request{Header: h}
	if v, err := r.Cookie(c.Session(secure)); err == nil {
		return v.Value
	}
	return ""
}

// FromCall is Secret for the call's headers and scheme, an identity.SecretOf.
func (c Cookies) FromCall(call kernel.Call) string { return c.Secret(call.Header, call.Secure) }

// Of is the session secret a request carries, or "".
func (c Cookies) Of(r *http.Request) string { return c.Secret(r.Header, Secure(r)) }

// Set hands id to the browser: __Host- prefixed and Secure over HTTPS, plain otherwise,
// since a browser drops a Secure cookie that arrived over plain HTTP.
func (c Cookies) Set(w http.ResponseWriter, r *http.Request, id string) {
	http.SetCookie(w, &http.Cookie{Name: c.Session(secure(r)), Value: id, Path: "/", HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode})
}

// Clear tells the browser to forget its session cookie under both names.
func (c Cookies) Clear(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: c.Session(true), Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: c.Session(false), Path: "/", MaxAge: -1, HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode})
}

func (s *Server) cookie(r *http.Request, kind string) string {
	return s.opts.Cookies.aux(kind, s.cookiePath(), secure(r))
}

func (c Cookies) aux(kind, path string, secure bool) string {
	switch {
	case !secure:
		return c.name(kind)
	case path == "/":
		return "__Host-" + c.name(kind)
	}
	return "__Secure-" + c.name(kind)
}

// SameOrigin reports whether a state-changing request came from this site's own pages.
func SameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		return err == nil && u.Host == webreq.Of(r).Host
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

// LocalPath is next when it is a path on this site, else "/": a redirect never leaves the site.
func LocalPath(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	if strings.ContainsFunc(next, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) {
		return "/"
	}
	return next
}

// Secure reports whether r came over HTTPS, as web mode's trusted-proxy view says.
func Secure(r *http.Request) bool {
	return webreq.Of(r).Secure()
}

func secure(r *http.Request) bool { return Secure(r) }

func origin(r *http.Request) string { return webreq.Of(r).Origin() }

func (s *Server) rotateSession(w http.ResponseWriter, r *http.Request, raised identity.Session) error {
	old := raised.ID
	secret, err := s.opts.Sessions.Start(r.Context(), raised)
	if err != nil {
		return err
	}
	s.opts.Cookies.Set(w, r, secret)
	return s.opts.Sessions.Store.Delete(r.Context(), old)
}

func (s *Server) startSession(r *http.Request, from identity.Session) (string, error) {
	if old := s.opts.Cookies.Of(r); old != "" {
		if err := s.opts.Sessions.Drop(r.Context(), old); err != nil {
			return "", err
		}
	}
	h, err := s.opts.Sessions.Start(r.Context(), from)
	if err == nil && s.opts.SignedIn != nil {
		s.opts.SignedIn(r.Context(), from)
	}
	return h, err
}
