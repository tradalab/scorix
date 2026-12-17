package identity

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"time"
)

const (
	DecisionAllow = "allow"
	DecisionDeny  = "deny"
)

// AuditRecord is one audited call. ActorLogin, ActorName and TargetLogin are as they were when the
// record was written; Credential is "session:<handle>" or "token:<id>", never a secret. Act is who
// the actor acted for, as "kind:id", first the person who started the call.
type AuditRecord struct {
	ID           string    `json:"id"`
	At           time.Time `json:"at"`
	ActorKind    string    `json:"actor_kind,omitempty"`
	ActorID      string    `json:"actor_id,omitempty"`
	ActorLogin   string    `json:"actor_login,omitempty"`
	ActorName    string    `json:"actor_name,omitempty"`
	Act          []string  `json:"act,omitempty"`
	Via          string    `json:"via,omitempty"`
	Procedure    string    `json:"procedure"`
	ResourceType string    `json:"resource_type,omitempty"`
	ResourceID   string    `json:"resource_id,omitempty"`
	Decision     string    `json:"decision,omitempty"`
	Engine       string    `json:"engine,omitempty"`
	Mode         string    `json:"mode,omitempty"`
	DurationMS   int64     `json:"duration_ms"`
	ErrorCode    string    `json:"error_code,omitempty"`
	Request      string    `json:"request,omitempty"`
	ClientIP     string    `json:"client_ip,omitempty"`
	UserAgent    string    `json:"user_agent,omitempty"`
	Credential   string    `json:"credential,omitempty"`
	TargetKind   string    `json:"target_kind,omitempty"`
	TargetID     string    `json:"target_id,omitempty"`
	TargetLogin  string    `json:"target_login,omitempty"`
}

// MaxAuditUserAgent is the most bytes of a user agent an AuditRecord keeps.
const MaxAuditUserAgent = 256

// AuditTargetUser is the TargetKind of a record whose call acted on a user account.
const AuditTargetUser = "user"

// AuditQuery picks a page of records, newest first; set fields match exactly, Since inclusive, Until
// exclusive. ActorLogin (TargetLogin) also matches ActorID == ActorLoginID (TargetID == TargetLoginID).
// Cursor is a previous List's next cursor; Limit 0 is 50 and is capped at 500.
type AuditQuery struct {
	ActorKind, ActorID       string
	ActorLogin, ActorLoginID string
	Procedure, Decision      string
	ResourceType, ResourceID string
	ClientIP, Credential     string
	TargetKind, TargetID     string
	TargetLogin              string
	TargetLoginID            string
	Since, Until             time.Time
	Cursor                   string
	Limit                    int
}

// PageLimit is q.Limit with its default and cap applied.
func (q AuditQuery) PageLimit() int { return UserQuery{Limit: q.Limit}.PageLimit() }

// AuditPosition is where a page ends: the at and id of its last record.
type AuditPosition struct {
	At time.Time
	ID string
}

// After is the position q.Cursor stands for, ok false for the first page, or ErrBadCursor.
func (q AuditQuery) After() (pos AuditPosition, ok bool, err error) {
	if q.Cursor == "" {
		return AuditPosition{}, false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
	if err != nil || len(b) < 9 || !isText(b[8:]) {
		return AuditPosition{}, false, ErrBadCursor
	}
	return AuditPosition{At: time.UnixMicro(int64(binary.BigEndian.Uint64(b))), ID: string(b[8:])}, true, nil
}

// AuditCursor is the cursor of the page that starts after r.
func AuditCursor(r AuditRecord) string {
	b := binary.BigEndian.AppendUint64(nil, uint64(r.At.UnixMicro()))
	return base64.RawURLEncoding.EncodeToString(append(b, r.ID...))
}

// Matches reports whether r passes q's filters, the cursor aside.
func (q AuditQuery) Matches(r AuditRecord) bool {
	switch {
	case q.ActorKind != "" && r.ActorKind != q.ActorKind,
		q.ActorID != "" && r.ActorID != q.ActorID,
		q.ActorLogin != "" && r.ActorLogin != q.ActorLogin && (q.ActorLoginID == "" || r.ActorID != q.ActorLoginID),
		q.Procedure != "" && r.Procedure != q.Procedure,
		q.Decision != "" && r.Decision != q.Decision,
		q.ResourceType != "" && r.ResourceType != q.ResourceType,
		q.ResourceID != "" && r.ResourceID != q.ResourceID,
		q.ClientIP != "" && r.ClientIP != q.ClientIP,
		q.Credential != "" && r.Credential != q.Credential,
		q.TargetKind != "" && r.TargetKind != q.TargetKind,
		q.TargetID != "" && r.TargetID != q.TargetID,
		q.TargetLogin != "" && r.TargetLogin != q.TargetLogin && (q.TargetLoginID == "" || r.TargetID != q.TargetLoginID),
		!q.Since.IsZero() && r.At.Before(q.Since),
		!q.Until.IsZero() && !r.At.Before(q.Until):
		return false
	}
	return true
}

// Before reports whether r sorts after pos in a newest first list.
func (pos AuditPosition) Before(r AuditRecord) bool {
	a, b := r.At.UnixMicro(), pos.At.UnixMicro()
	return a < b || a == b && r.ID < pos.ID
}

// AuditStore keeps audit records. Times are kept to the microsecond. List returns one page and
// the cursor of the next, "" on the last page; Sweep drops records older than before.
type AuditStore interface {
	Append(ctx context.Context, r AuditRecord) error
	List(ctx context.Context, q AuditQuery) ([]AuditRecord, string, error)
	Sweep(ctx context.Context, before time.Time) (int, error)
}

// DefaultAuditRetention is how long auditlog.AuditLog keeps records when Retention is zero.
const DefaultAuditRetention = 90 * 24 * time.Hour
