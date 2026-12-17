package auditlog

import (
	"context"
	"encoding/hex"
	"unicode/utf8"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
)

// Origin is where a call came from, as the audit record keeps it. Credential is
// SessionCredential or TokenCredential, never the secret itself.
type Origin struct {
	ClientIP   string
	UserAgent  string
	Credential string
}

type originKey struct{}

// WithOrigin returns ctx carrying o, the user agent cut to identity.MaxAuditUserAgent bytes.
func WithOrigin(ctx context.Context, o Origin) context.Context {
	o.UserAgent = TruncateUserAgent(o.UserAgent)
	return context.WithValue(ctx, originKey{}, o)
}

// OriginFrom is the Origin WithOrigin put on ctx, zero when none.
func OriginFrom(ctx context.Context) Origin {
	o, _ := ctx.Value(originKey{}).(Origin)
	return o
}

// SessionCredential names a web session by its handle.
func SessionCredential(handle string) string { return "session:" + handle }

// TokenCredential names an access token by its id, the SHA-256 of its text in hex, as
// sys:auth:tokens:list shows it.
func TokenCredential(token string) string {
	h := pat.Hash(token)
	return "token:" + hex.EncodeToString(h[:])
}

func credentialOf(ctx context.Context) string {
	if info, ok := kernel.AuthInfoFrom(ctx); ok && info.Session != "" {
		return SessionCredential(info.Session)
	}
	return ""
}

// TruncateUserAgent cuts ua to identity.MaxAuditUserAgent bytes on a rune boundary.
func TruncateUserAgent(ua string) string {
	if len(ua) <= identity.MaxAuditUserAgent {
		return ua
	}
	cut := ua[:identity.MaxAuditUserAgent]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
