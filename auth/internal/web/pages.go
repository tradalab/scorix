package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"strings"

	"github.com/tradalab/scorix/auth/identity"
)

// Brand names and styles the pages of one app. LogoURL is a same-origin path or an https URL;
// CSS is appended to the built-in style; Template replaces page.html, given the data auth.md lists.
type Brand struct {
	Title, LogoURL, CSS, Template string
}

type brandView struct {
	Title, LogoURL string
}

// MailFunc rewords one mail: data holds its values and the built-in subject and text. An empty
// subject or text keeps the built-in one; an error sends nothing.
type MailFunc func(ctx context.Context, kind string, data map[string]any) (subject, text string, err error)

const (
	MailMagicLink      = "magic_link"
	MailPasswordReset  = "password_reset"
	MailSecurityNotice = "security_notice"
)

func checkPrefix(p string) (string, error) {
	if p == "" {
		return DefaultPrefix, nil
	}
	bad := !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/")
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		bad = bad || seg == "" || seg == "." || seg == ".." || strings.ContainsFunc(seg, func(r rune) bool { return !stemChar(r) && r != '~' })
	}
	if bad {
		return "", fmt.Errorf("web: the page prefix %q is not a path such as /auth: segments of A-Z a-z 0-9 . _ - ~, no trailing /", p)
	}
	return p, nil
}

// Path is p, such as "/login", under the prefix the pages live at.
func (s *Server) Path(p string) string { return s.prefix + p }

func (s *Server) cookiePath() string { return s.prefix + "/" }

func checkLogo(raw string) (imgSrc string, err error) {
	if raw == "" {
		return "", nil
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") && !strings.ContainsAny(raw, "\\ \t\r\n") {
		return "'self'", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(u.Host, "'; ") {
		return "", fmt.Errorf("web: the logo %q must be a path on this site or an https URL", raw)
	}
	return "https://" + u.Host, nil
}

func (s *Server) dress(b Brand) error {
	imgSrc, err := checkLogo(b.LogoURL)
	if err != nil {
		return err
	}
	source := pageSource
	if b.Template != "" {
		source = b.Template
	}
	page, err := template.New("page").Parse(source)
	if err != nil {
		return fmt.Errorf("web: the page template: %w", err)
	}
	s.page, s.brand = page, brandView{Title: b.Title, LogoURL: b.LogoURL}
	s.style = pageStyle
	if b.CSS != "" {
		if strings.Contains(strings.ToLower(b.CSS), "</style") {
			return errors.New("web: the page CSS holds </style")
		}
		s.style += "\n" + b.CSS
	}
	img := "data:"
	if imgSrc != "" {
		img += " " + imgSrc
	}
	s.csp = "default-src 'none'; style-src " + cspHash(s.style) + "; script-src 'self' " + cspHash(fragmentScript) +
		"; connect-src 'self'; img-src " + img + "; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
	return nil
}

func (s *Server) compose(ctx context.Context, kind string, u identity.User, lang string, data map[string]any, subject, text string) (string, string, bool) {
	if s.opts.Mail == nil {
		return subject, text, true
	}
	data["lang"], data["user_id"], data["login"], data["name"], data["email"] = lang, u.ID, u.Login, u.Name, mailTo(u)
	data["subject"], data["text"] = subject, text
	sub, body, err := s.opts.Mail(ctx, kind, data)
	if err != nil {
		logf(ctx, "web: the app's Mail refused a mail, so it was not sent", "kind", kind, "user", u.ID, "err", err)
		return "", "", false
	}
	if sub == "" {
		sub = subject
	}
	if body == "" {
		body = text
	}
	return sub, body, true
}
