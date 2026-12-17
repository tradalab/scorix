package identity

import (
	"context"
	"time"
)

// Notice is a security notice the app shows its user, for apps that send no mail. Data holds
// strings the page words it with; a non-empty Dedup keeps one notice per user for it.
type Notice struct {
	ID      string            `json:"id"`
	UserID  string            `json:"user_id"`
	Kind    string            `json:"kind"`
	Data    map[string]string `json:"data,omitempty"`
	Dedup   string            `json:"-"`
	Created time.Time         `json:"created"`
	Read    time.Time         `json:"read,omitzero"`
}

// The kinds of Notice the module raises. NoticeCredential carries "change" as the mail does.
const (
	NoticeCredential   = "credential"
	NoticeNewIP        = "signin_new_ip"
	NoticeFailures     = "signin_failures"
	NoticeExpiry       = "expiry"
	NoticeMFASuggested = "mfa_suggested"
)

// NoticeQuery picks a page of one user's notices, newest first; Cursor and Limit page as
// AuditQuery does.
type NoticeQuery struct {
	UserID string
	Unread bool
	Cursor string
	Limit  int
}

// NoticeStore keeps notices. AddNotice of a Dedup the user already has adds nothing and
// reports false; ReadNotices with no ids marks all of the user's, and counts what it changed.
// UnreadNotices counts the user's notices not yet read; DeleteNotices drops all of a user's.
type NoticeStore interface {
	AddNotice(ctx context.Context, n Notice) (bool, error)
	Notices(ctx context.Context, q NoticeQuery) ([]Notice, string, error)
	UnreadNotices(ctx context.Context, userID string) (int, error)
	ReadNotices(ctx context.Context, userID string, ids []string, at time.Time) (int, error)
	SweepNotices(ctx context.Context, before time.Time) (int, error)
	DeleteNotices(ctx context.Context, userID string) (int, error)
}

// NoticeRetention is how long a notice is kept.
const NoticeRetention = 180 * 24 * time.Hour

// Position is where a notice page ends, for the cursor of the next.
func (n Notice) Position() AuditPosition { return AuditPosition{At: n.Created, ID: n.ID} }

// NoticeCursor is the cursor of the page that starts after n.
func NoticeCursor(n Notice) string { return AuditCursor(AuditRecord{At: n.Created, ID: n.ID}) }

// After is the position q.Cursor stands for, ok false for the first page, or ErrBadCursor.
func (q NoticeQuery) After() (AuditPosition, bool, error) {
	return AuditQuery{Cursor: q.Cursor}.After()
}

// PageLimit is q.Limit with its default and cap applied.
func (q NoticeQuery) PageLimit() int { return UserQuery{Limit: q.Limit}.PageLimit() }
