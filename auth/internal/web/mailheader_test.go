package web

import (
	"context"
	"errors"
	"testing"

	"github.com/tradalab/scorix/auth/identity"
)

func TestAMailWithALineBreakInItsAddressOrSubjectIsNotSent(t *testing.T) {
	subject := "Sign in"
	box := &mailbox{sent: make(chan mail, 10)}
	s, _ := storesSite(t, Options{Mailer: box, Origin: "https://app.example/", Mail: func(context.Context, string, map[string]any) (string, string, error) {
		return subject, "", nil
	}})
	ana := s.user(t, identity.User{Login: "ana", Email: "ana@example.com"}, goodPassword)
	ctx := context.Background()
	s.srv.mail(ctx, MailSecurityNotice, ana, "ana@example.com", "en", map[string]any{}, "x", "body")
	if got := box.next(t); got.subject != "Sign in" {
		t.Fatalf("a clean mail: %+v", got)
	}
	subject = "Sign in\r\nBcc: mallory@evil.example"
	s.srv.mail(ctx, MailSecurityNotice, ana, "ana@example.com", "en", map[string]any{}, "x", "body")
	box.none(t)
	subject = "Sign in"
	s.srv.mail(ctx, MailSecurityNotice, ana, "ana@example.com\nBcc: mallory@evil.example", "en", map[string]any{}, "x", "body")
	box.none(t)
}

func TestAProfileTextWithAControlCharacterIsRefused(t *testing.T) {
	s, _ := storesSite(t, Options{})
	ctx := context.Background()
	acc := s.srv.Accounts()
	for _, u := range []identity.User{
		{Login: "ana\r\nx"},
		{Login: "bo", Name: "Bo\x00"},
		{Login: "cy", Email: "cy@example.com\nBcc: x@evil.example"},
	} {
		if _, err := acc.Create(ctx, u, goodPassword, nil); !errors.Is(err, identity.ErrBadText) {
			t.Fatalf("creating %+q: %v", u.Login, err)
		}
	}
	dee := s.user(t, identity.User{Login: "dee"}, goodPassword)
	name := "Dee\nSmith"
	if _, err := acc.UpdateProfile(ctx, dee.ID, Profile{Name: &name}); !errors.Is(err, identity.ErrBadText) {
		t.Fatalf("a profile name with a line break: %v", err)
	}
	name = "Dee Smith"
	if _, err := acc.UpdateProfile(ctx, dee.ID, Profile{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if got := withClaims(identity.User{Name: "Dee"}, map[string]any{"name": "Evil\r\nName", "email": "e@x.example\r\n"}); got.Name != "Dee" || got.Email != "" {
		t.Fatalf("claims with control characters were taken: %+v", got)
	}
}
