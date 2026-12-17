package web

import (
	"context"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

const changedLink = "link"

func mailTo(u identity.User) string {
	if u.Email != "" {
		return u.Email
	}
	if strings.Contains(u.Login, "@") {
		return u.Login
	}
	return ""
}

func (s *Server) notify(ctx context.Context, u identity.User, change string) {
	if st, _ := s.attached(); st.Notices != nil {
		n := identity.Notice{ID: identity.NewID(), UserID: u.ID, Kind: identity.NoticeCredential, Data: map[string]string{"change": change}, Created: s.now()}
		if _, err := st.Notices.AddNotice(ctx, n); err != nil {
			logf(ctx, "web: a security notice was not stored", "user", u.ID, "change", change, "err", err)
		}
	}
	to := mailTo(u)
	if s.opts.Mailer == nil || to == "" {
		return
	}
	lang, ok := s.catalog.best(u.Locale)
	if !ok {
		lang = defaultLang
	}
	t := s.catalog.texts(lang)
	zone := time.UTC
	if u.ZoneInfo != "" {
		if loc, err := time.LoadLocation(u.ZoneInfo); err == nil {
			zone = loc
		}
	}
	at := s.now().In(zone).Format("2006-01-02 15:04 MST")
	text := t.Get("notify_"+change) + "\n\n" + t.Get("notify_footer", "time", at)
	data := map[string]any{"change": change, "time": at}
	s.detach(ctx, func(ctx context.Context) {
		s.mail(ctx, MailSecurityNotice, u, to, lang, data, t.Get("notify_subject"), text)
	})
}
