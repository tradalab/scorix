package auditlog

import (
	"github.com/tradalab/scorix/auth/identity"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/redact"
)

// AuditLog records audited calls in Store and keeps them for Retention. Users, when set, gives
// each record its actor's and its user target's login and name at the time. Target names whom a
// call acted on, with the login when it already knows it; Sink, when set, also receives every stored record.
type AuditLog struct {
	Store     identity.AuditStore
	Retention time.Duration
	Now       func() time.Time
	Users     identity.UserStore
	Target    func(ctx context.Context, a kernel.Audit) (kind, id, login string)
	Sink      Sink

	mu    sync.Mutex
	names map[string]actorName
}

type actorName struct {
	login, name string
	at          time.Time
}

func (l *AuditLog) snapshot(ctx context.Context, r *identity.AuditRecord) {
	if r.ActorKind == string(kernel.User) || r.ActorKind == string(kernel.Service) {
		if n, ok := l.nameOf(ctx, r.ActorID); ok {
			r.ActorLogin, r.ActorName = n.login, n.name
		}
	}
	if r.TargetKind == identity.AuditTargetUser && r.TargetLogin == "" {
		if n, ok := l.nameOf(ctx, r.TargetID); ok {
			r.TargetLogin = n.login
		}
	}
}

// Note reads the login of user userID now, so the record of a call that deletes them still has it.
func (l *AuditLog) Note(ctx context.Context, userID string) { _, _ = l.readName(ctx, userID) }

func (l *AuditLog) nameOf(ctx context.Context, userID string) (actorName, bool) {
	if l.Users == nil || userID == "" {
		return actorName{}, false
	}
	now := l.now()
	l.mu.Lock()
	n, ok := l.names[userID]
	l.mu.Unlock()
	if ok && now.Sub(n.at) < actorNameTTL {
		return n, true
	}
	return l.readName(ctx, userID)
}

func (l *AuditLog) readName(ctx context.Context, userID string) (actorName, bool) {
	if l.Users == nil {
		return actorName{}, false
	}
	u, err := l.Users.Get(ctx, userID)
	if err != nil {
		return actorName{}, false
	}
	n := actorName{login: u.Login, name: u.Name, at: l.now()}
	l.mu.Lock()
	if l.names == nil || len(l.names) >= actorNameSweepAt {
		l.names = map[string]actorName{}
	}
	l.names[userID] = n
	l.mu.Unlock()
	return n, true
}

// SQLAuditor is an AuditLog on store keeping records for retention, 0 for identity.DefaultAuditRetention.
func SQLAuditor(store identity.AuditStore, retention time.Duration) *AuditLog {
	return &AuditLog{Store: store, Retention: retention}
}

func (l *AuditLog) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Auditor is l as a kernel.Auditor.
func (l *AuditLog) Auditor() kernel.Auditor { return l.Record }

// Record stores a as one AuditRecord; a failure is logged, never returned.
func (l *AuditLog) Record(ctx context.Context, a kernel.Audit) {
	r := l.recordOf(ctx, a)
	l.snapshot(ctx, &r)
	l.append(ctx, r)
}

func (l *AuditLog) append(ctx context.Context, r identity.AuditRecord) {
	if err := l.Store.Append(ctx, r); err != nil {
		observe.Log(ctx).Error("identity: store audit record", "procedure", r.Procedure, "err", err)
	}
	if l.Sink != nil {
		l.Sink.Write(ctx, r)
	}
}

func (l *AuditLog) recordOf(ctx context.Context, a kernel.Audit) identity.AuditRecord {
	r := identity.AuditRecord{
		ID:         identity.NewID(),
		At:         l.now(),
		ActorKind:  string(a.Principal.Kind),
		ActorID:    a.Principal.ID,
		Via:        string(kernel.ViaFrom(ctx)),
		Procedure:  a.Procedure,
		DurationMS: a.Duration.Milliseconds(),
		Decision:   identity.DecisionAllow,
	}
	if r.Via == "" {
		r.Via = a.Transport
	}
	for _, p := range kernel.ActFrom(ctx) {
		r.Act = append(r.Act, string(p.Kind)+":"+p.ID)
	}
	if a.Err != nil {
		r.ErrorCode = fault.CodeOf(a.Err)
		if r.ErrorCode == "" {
			r.ErrorCode = fault.CodeInternal
		}
		r.Decision = ""
		if r.ErrorCode == fault.CodeDenied || r.ErrorCode == fault.CodeUnauthenticated {
			r.Decision = identity.DecisionDeny
		}
	}
	if a.Decision != "" {
		r.Decision = a.Decision
	}
	r.ResourceType, r.ResourceID = a.Resource.Type, a.Resource.ID
	o := OriginFrom(ctx)
	r.ClientIP, r.UserAgent, r.Credential = o.ClientIP, o.UserAgent, o.Credential
	if r.Credential == "" {
		r.Credential = credentialOf(ctx)
	}
	if l.Target != nil {
		r.TargetKind, r.TargetID, r.TargetLogin = l.Target(ctx, a)
	}
	if a.Request != nil {
		if b, err := protojson.Marshal(redact.Log(a.Request)); err == nil {
			var compact bytes.Buffer
			if json.Compact(&compact, b) == nil {
				r.Request = compact.String()
			}
		}
	} else {
		r.Request = a.RequestJSON()
	}
	return r
}

// Sweep drops records older than the retention.
func (l *AuditLog) Sweep(ctx context.Context) (int, error) {
	keep := l.Retention
	if keep <= 0 {
		keep = identity.DefaultAuditRetention
	}
	return l.Store.Sweep(ctx, l.now().Add(-keep))
}

// List is one page of records matching q, and the cursor of the next. With Users set, an
// ActorLogin or TargetLogin with no matching ID also matches the user who has that login now.
func (l *AuditLog) List(ctx context.Context, q identity.AuditQuery) ([]identity.AuditRecord, string, error) {
	if err := l.resolveLogin(ctx, &q); err != nil {
		return nil, "", err
	}
	return l.Store.List(ctx, q)
}

func (l *AuditLog) resolveLogin(ctx context.Context, q *identity.AuditQuery) error {
	for _, f := range []struct{ login, id *string }{{&q.ActorLogin, &q.ActorLoginID}, {&q.TargetLogin, &q.TargetLoginID}} {
		if *f.login == "" || *f.id != "" || l.Users == nil {
			continue
		}
		u, err := l.Users.ByLogin(ctx, *f.login)
		switch {
		case errors.Is(err, identity.ErrNoUser):
			continue
		case err != nil:
			return err
		}
		*f.id = u.ID
	}
	return nil
}

// Export writes every record matching q to w as JSON Lines, newest first, from q.Cursor on.
func (l *AuditLog) Export(ctx context.Context, w io.Writer, q identity.AuditQuery) error {
	if err := l.resolveLogin(ctx, &q); err != nil {
		return err
	}
	q.Limit = identity.MaxListLimit
	enc := json.NewEncoder(w)
	for {
		page, next, err := l.Store.List(ctx, q)
		if err != nil {
			return err
		}
		for _, r := range page {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		q.Cursor = next
	}
}

// AuditSignIn is the Procedure of the audit record each sign-in attempt leaves.
const AuditSignIn = "signin"

// AuditSignInLink is the Procedure of the record a person leaves by linking a provider sign-in to
// their local account; Request names the source and the subject.
const AuditSignInLink = "signin.link"

const signInVia = "web"

var signInResults = map[string]string{
	identity.EventSignInSucceeded: SignInSucceeded,
	identity.EventSignInFailed:    SignInFailed,
	identity.EventSignInThrottled: SignInThrottled,
}

// SignIn is one sign-in attempt as the audit store keeps it. Methods are the amr values of a
// success; Factor names the step that failed or was throttled, "" for the password.
type SignIn struct {
	At        time.Time `json:"-"`
	Result    string    `json:"result"`
	IP        string    `json:"ip,omitempty"`
	UserAgent string    `json:"userAgent,omitempty"`
	Methods   []string  `json:"amr,omitempty"`
	Factor    string    `json:"factor,omitempty"`
	Source    string    `json:"source,omitempty"`
}

// RecordEvent stores a signin.succeeded, signin.failed or signin.throttled event as one
// AuditRecord under AuditSignIn, and a link made at sign-in under AuditSignInLink, the user it was
// about as the actor; other events are ignored.
func (l *AuditLog) RecordEvent(ctx context.Context, e identity.Event) {
	if source, linked := e.Data["linked"].(string); linked && e.Type == identity.EventUserUpdated {
		l.recordLink(ctx, e, source)
		return
	}
	result, ok := signInResults[e.Type]
	if !ok {
		return
	}
	si := SignIn{Result: result}
	si.IP, _ = e.Data["ip"].(string)
	si.UserAgent, _ = e.Data["user_agent"].(string)
	si.Factor, _ = e.Data["factor"].(string)
	si.Source, _ = e.Data["source"].(string)
	switch amr := e.Data["amr"].(type) {
	case []string:
		si.Methods = amr
	case []any:
		for _, m := range amr {
			if s, ok := m.(string); ok {
				si.Methods = append(si.Methods, s)
			}
		}
	}
	body, _ := json.Marshal(si)
	at := e.At
	if at.IsZero() {
		at = l.now()
	}
	r := identity.AuditRecord{ID: identity.NewID(), At: at, Via: signInVia, Procedure: AuditSignIn, Decision: identity.DecisionAllow, Request: string(body),
		ClientIP: si.IP, UserAgent: TruncateUserAgent(si.UserAgent)}
	if e.User != "" {
		r.TargetKind, r.TargetID = identity.AuditTargetUser, e.User
	}
	if e.User != "" {
		r.ActorKind, r.ActorID = string(kernel.User), e.User
		l.snapshot(ctx, &r)
	}
	switch result {
	case SignInFailed:
		r.Decision, r.ErrorCode = identity.DecisionDeny, fault.CodeUnauthenticated
	case SignInThrottled:
		r.Decision, r.ErrorCode = identity.DecisionDeny, fault.CodeOverloaded
	}
	l.append(ctx, r)
}

func (l *AuditLog) recordLink(ctx context.Context, e identity.Event, source string) {
	subject, _ := e.Data["subject"].(string)
	ip, _ := e.Data["ip"].(string)
	agent, _ := e.Data["user_agent"].(string)
	body, _ := json.Marshal(map[string]string{"source": source, "subject": subject})
	at := e.At
	if at.IsZero() {
		at = l.now()
	}
	r := identity.AuditRecord{ID: identity.NewID(), At: at, Via: signInVia, Procedure: AuditSignInLink, Decision: identity.DecisionAllow, Request: string(body),
		ActorKind: string(kernel.User), ActorID: e.User, TargetKind: identity.AuditTargetUser, TargetID: e.User, ClientIP: ip, UserAgent: TruncateUserAgent(agent)}
	l.snapshot(ctx, &r)
	l.append(ctx, r)
}

// SignIns is one page of the sign-in attempts about user userID, newest first, and the cursor
// of the next; cursor and limit page as AuditQuery does.
func (l *AuditLog) SignIns(ctx context.Context, userID, cursor string, limit int) ([]SignIn, string, error) {
	page, next, err := l.Store.List(ctx, identity.AuditQuery{ActorKind: string(kernel.User), ActorID: userID, Procedure: AuditSignIn, Cursor: cursor, Limit: limit})
	if err != nil {
		return nil, "", err
	}
	out := make([]SignIn, 0, len(page))
	for _, r := range page {
		var si SignIn
		if err := json.Unmarshal([]byte(r.Request), &si); err != nil || si.Result == "" {
			si = SignIn{Result: SignInFailed}
			if r.Decision == identity.DecisionAllow {
				si.Result = SignInSucceeded
			}
		}
		si.At = r.At
		out = append(out, si)
	}
	return out, next, nil
}

const (
	actorNameTTL     = 30 * time.Second
	actorNameSweepAt = 4096
)

const (
	SignInSucceeded = "succeeded"
	SignInFailed    = "failed"
	SignInThrottled = "throttled"
)
