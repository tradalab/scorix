package web

import (
	"context"

	"github.com/tradalab/scorix/auth/identity"
)

func withClaims(u identity.User, claims map[string]any) identity.User {
	if v, ok := claims["name"].(string); ok && identity.CheckText(v) == nil {
		u.Name = v
	}
	if v, ok := claims["email"].(string); ok && identity.CheckText(v) == nil {
		if v != u.Email {
			u.EmailVerified = false
		}
		u.Email = v
	}
	if verified, said := emailVerified(claims); said {
		u.EmailVerified = verified && u.Email != ""
	}
	if v, ok := claims["locale"].(string); ok {
		if tag, err := identity.NormalizeLocale(v); err == nil {
			u.Locale = tag
		}
	}
	if v, ok := claims["zoneinfo"].(string); ok && identity.CheckZone(v) == nil {
		u.ZoneInfo = v
	}
	return u
}

func sameProfile(a, b identity.User) bool {
	return a.Name == b.Name && a.Email == b.Email && a.EmailVerified == b.EmailVerified && a.Locale == b.Locale && a.ZoneInfo == b.ZoneInfo
}

func (s *Server) syncProfile(ctx context.Context, u identity.User, source string, claims map[string]any) (identity.User, error) {
	if u.Source != source {
		return u, nil
	}
	next := withClaims(u, claims)
	if sameProfile(u, next) {
		return u, nil
	}
	return s.Accounts().Update(ctx, u.ID, UserChange{Name: &next.Name, Email: &next.Email, EmailVerified: &next.EmailVerified,
		Locale: &next.Locale, ZoneInfo: &next.ZoneInfo})
}
