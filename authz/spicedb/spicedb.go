// Package spicedb is an authz.Engine that asks SpiceDB over gRPC through authzed-go. The
// resource is <type>:<id>, the subject user:<id> (team:<id>#member for a team), and the
// permission is the action with each dot written as an underscore.
package spicedb

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/tradalab/scorix/authz"
)

// Consistency is how fresh the data SpiceDB answers from must be.
type Consistency string

const (
	// MinimizeLatency answers from cache, but never older than the Engine's own last write.
	MinimizeLatency Consistency = "minimize_latency"
	FullyConsistent Consistency = "fully_consistent"
)

// MaxList is the page size List asks for when the caller sets none.
const MaxList = 1000

const bulkSize = 100

// SubjectRelations is the relation a subject of each type is written with, such as
// team:<id>#member; a type not named here is written without one.
var SubjectRelations = map[string]string{"team": "member"}

// Options says where SpiceDB is. Token is the preshared key, sent as a bearer token;
// Insecure dials without TLS. Permission maps an action to a permission name. Global stands for
// the resource of a request that names none, global:global when zero.
type Options struct {
	Endpoint    string
	Token       string
	Insecure    bool
	Consistency Consistency
	Permission  func(action string) string
	Global      authz.Entity
	DialOptions []grpc.DialOption
}

// Engine is an authz.Engine, Batcher, Lister and Writer over one SpiceDB. A conditional
// result is a denial, and an unknown permission is a denial rather than an error.
type Engine struct {
	conn *grpc.ClientConn
	c    v1.PermissionsServiceClient
	o    Options

	writeMu sync.Mutex
	mu      sync.Mutex
	written string
}

var (
	_ authz.Engine    = (*Engine)(nil)
	_ authz.Batcher   = (*Engine)(nil)
	_ authz.Lister    = (*Engine)(nil)
	_ authz.Writer    = (*Engine)(nil)
	_ authz.Hierarchy = (*Engine)(nil)
)

// ParentRelation is the relation a child resource names its parent by, as testdata/schema.zed
// defines it: connection:<id>#parent@group:<id>.
const ParentRelation = "parent"

type bearer struct {
	token  string
	secure bool
}

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + b.token}, nil
}

func (b bearer) RequireTransportSecurity() bool { return b.secure }

// New dials o.Endpoint, which is required; Close releases the connection.
func New(o Options) (*Engine, error) {
	if o.Endpoint == "" {
		return nil, errors.New("spicedb: Options.Endpoint is empty")
	}
	switch o.Consistency {
	case "":
		o.Consistency = MinimizeLatency
	case MinimizeLatency, FullyConsistent:
	default:
		return nil, fmt.Errorf("spicedb: consistency %q: want %s or %s", o.Consistency, MinimizeLatency, FullyConsistent)
	}
	if o.Permission == nil {
		o.Permission = Permission
	}
	if o.Global.Type == "" {
		o.Global = authz.Entity{Type: "global", ID: "global"}
	}
	transport := insecure.NewCredentials()
	if !o.Insecure {
		transport = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(transport)}
	if o.Token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(bearer{token: o.Token, secure: !o.Insecure}))
	}
	conn, err := grpc.NewClient(o.Endpoint, append(opts, o.DialOptions...)...)
	if err != nil {
		return nil, fmt.Errorf("spicedb: %w", err)
	}
	return &Engine{conn: conn, c: v1.NewPermissionsServiceClient(conn), o: o}, nil
}

// Close closes the connection to SpiceDB.
func (e *Engine) Close() error { return e.conn.Close() }

// Permission is the default action mapping: connection.read becomes connection_read.
func Permission(action string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return '_'
	}, action)
}

func (e *Engine) consistency() *v1.Consistency {
	if e.o.Consistency == FullyConsistent {
		return &v1.Consistency{Requirement: &v1.Consistency_FullyConsistent{FullyConsistent: true}}
	}
	e.mu.Lock()
	token := e.written
	e.mu.Unlock()
	if token != "" {
		return &v1.Consistency{Requirement: &v1.Consistency_AtLeastAsFresh{AtLeastAsFresh: &v1.ZedToken{Token: token}}}
	}
	return &v1.Consistency{Requirement: &v1.Consistency_MinimizeLatency{MinimizeLatency: true}}
}

func (e *Engine) wrote(t *v1.ZedToken) {
	if t == nil || t.Token == "" {
		return
	}
	e.mu.Lock()
	e.written = t.Token
	e.mu.Unlock()
}

func object(en authz.Entity) *v1.ObjectReference {
	return &v1.ObjectReference{ObjectType: en.Type, ObjectId: en.ID}
}

func (e *Engine) asked(en authz.Entity) *v1.ObjectReference {
	if en.Type == "" {
		en = e.o.Global
	}
	return object(en)
}

func subject(en authz.Entity) *v1.SubjectReference {
	t := en.Type
	if t == "" {
		t = "user"
	}
	return &v1.SubjectReference{Object: &v1.ObjectReference{ObjectType: t, ObjectId: en.ID}, OptionalRelation: SubjectRelations[t]}
}

func caveatContext(m map[string]any) (*structpb.Struct, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("spicedb: context: %w", err)
	}
	var plain map[string]any
	if err := json.Unmarshal(b, &plain); err != nil {
		return nil, fmt.Errorf("spicedb: context: %w", err)
	}
	s, err := structpb.NewStruct(plain)
	if err != nil {
		return nil, fmt.Errorf("spicedb: context: %w", err)
	}
	return s, nil
}

func unknownPermission(st *status.Status) bool {
	if st.Code() != codes.FailedPrecondition && st.Code() != codes.InvalidArgument {
		return false
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.Reason == v1.ErrorReason_ERROR_REASON_UNKNOWN_RELATION_OR_PERMISSION.String() {
			return true
		}
	}
	return false
}

func decision(p v1.CheckPermissionResponse_Permissionship) authz.Decision {
	switch p {
	case v1.CheckPermissionResponse_PERMISSIONSHIP_HAS_PERMISSION:
		return authz.Decision{Allow: true, Reason: "spicedb"}
	case v1.CheckPermissionResponse_PERMISSIONSHIP_CONDITIONAL_PERMISSION:
		return authz.Decision{Reason: "spicedb_conditional"}
	}
	return authz.Decision{}
}

func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	cc, err := caveatContext(r.Context)
	if err != nil {
		return authz.Decision{}, err
	}
	resp, err := e.c.CheckPermission(ctx, &v1.CheckPermissionRequest{
		Consistency: e.consistency(),
		Resource:    e.asked(r.Resource),
		Permission:  e.o.Permission(r.Action),
		Subject:     subject(r.Subject),
		Context:     cc,
	})
	if err != nil {
		if unknownPermission(status.Convert(err)) {
			return authz.Decision{Reason: "spicedb_unknown_permission"}, nil
		}
		return authz.Decision{}, fmt.Errorf("spicedb: %w", err)
	}
	return decision(resp.GetPermissionship()), nil
}

func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	out := make([]authz.Decision, 0, len(rs))
	for start := 0; start < len(rs); start += bulkSize {
		chunk := rs[start:min(start+bulkSize, len(rs))]
		items := make([]*v1.CheckBulkPermissionsRequestItem, len(chunk))
		for i, r := range chunk {
			cc, err := caveatContext(r.Context)
			if err != nil {
				return nil, err
			}
			items[i] = &v1.CheckBulkPermissionsRequestItem{Resource: e.asked(r.Resource), Permission: e.o.Permission(r.Action), Subject: subject(r.Subject), Context: cc}
		}
		resp, err := e.c.CheckBulkPermissions(ctx, &v1.CheckBulkPermissionsRequest{Consistency: e.consistency(), Items: items})
		if err != nil {
			return nil, fmt.Errorf("spicedb: %w", err)
		}
		if len(resp.GetPairs()) != len(chunk) {
			return nil, fmt.Errorf("spicedb: %d answers to %d checks", len(resp.GetPairs()), len(chunk))
		}
		for _, p := range resp.GetPairs() {
			if pe := p.GetError(); pe != nil {
				st := status.FromProto(pe)
				if !unknownPermission(st) {
					return nil, fmt.Errorf("spicedb: %w", st.Err())
				}
				out = append(out, authz.Decision{Reason: "spicedb_unknown_permission"})
				continue
			}
			out = append(out, decision(p.GetItem().GetPermissionship()))
		}
	}
	return out, nil
}

// List streams LookupResources for at most page.Limit ids (MaxList when unset); a
// conditional result is left out, and the token is SpiceDB's cursor.
func (e *Engine) List(ctx context.Context, sub authz.Entity, action, typ string, page authz.Page) ([]string, authz.Page, error) {
	limit := page.Limit
	if limit <= 0 || limit > MaxList {
		limit = MaxList
	}
	cc, err := caveatContext(authz.CallContext(ctx))
	if err != nil {
		return nil, authz.Page{}, err
	}
	req := &v1.LookupResourcesRequest{
		Consistency:        e.consistency(),
		ResourceObjectType: typ,
		Permission:         e.o.Permission(action),
		Subject:            subject(sub),
		OptionalLimit:      uint32(limit),
		Context:            cc,
	}
	if page.Token != "" {
		req.OptionalCursor = &v1.Cursor{Token: page.Token}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := e.c.LookupResources(ctx, req)
	if err != nil {
		return nil, authz.Page{}, fmt.Errorf("spicedb: %w", err)
	}
	var ids []string
	var cursor string
	seen := 0
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if unknownPermission(status.Convert(err)) {
				return nil, authz.Page{}, nil
			}
			return nil, authz.Page{}, fmt.Errorf("spicedb: %w", err)
		}
		seen++
		cursor = resp.GetAfterResultCursor().GetToken()
		if resp.GetPermissionship() == v1.LookupPermissionship_LOOKUP_PERMISSIONSHIP_HAS_PERMISSION {
			ids = append(ids, resp.GetResourceObjectId())
		}
	}
	if seen < limit || cursor == "" {
		return ids, authz.Page{}, nil
	}
	return ids, authz.Page{Token: cursor, Limit: page.Limit}, nil
}

func relationship(t authz.Tuple) *v1.Relationship {
	rel := &v1.Relationship{Resource: object(t.Resource), Relation: t.Relation, Subject: subject(t.Subject)}
	if !t.Expires.IsZero() {
		rel.OptionalExpiresAt = timestamppb.New(t.Expires)
	}
	return rel
}

func (e *Engine) write(ctx context.Context, op v1.RelationshipUpdate_Operation, t authz.Tuple) error {
	return e.writeRel(ctx, op, relationship(t))
}

func (e *Engine) writeRel(ctx context.Context, op v1.RelationshipUpdate_Operation, rel *v1.Relationship) error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	resp, err := e.c.WriteRelationships(ctx, &v1.WriteRelationshipsRequest{
		Updates: []*v1.RelationshipUpdate{{Operation: op, Relationship: rel}},
	})
	if err != nil {
		return fmt.Errorf("spicedb: %w", err)
	}
	e.wrote(resp.GetWrittenAt())
	return nil
}

// Grant touches the relationship, so granting twice is no error. A Tuple with Expires needs
// relationship expiration in the schema: "use expiration" and "relation r: user with expiration".
func (e *Engine) Grant(ctx context.Context, t authz.Tuple) error {
	return e.write(ctx, v1.RelationshipUpdate_OPERATION_TOUCH, t)
}

// Revoke deletes the relationship; revoking a missing one is no error.
func (e *Engine) Revoke(ctx context.Context, t authz.Tuple) error {
	return e.write(ctx, v1.RelationshipUpdate_OPERATION_DELETE, t)
}

// Tuples reads the relationships q matches; the token is SpiceDB's cursor.
func (e *Engine) Tuples(ctx context.Context, q authz.TupleQuery) ([]authz.Tuple, string, error) {
	f := &v1.RelationshipFilter{ResourceType: q.Resource.Type, OptionalResourceId: q.Resource.ID, OptionalRelation: q.Relation}
	if q.Subject.Type != "" || q.Subject.ID != "" {
		t := q.Subject.Type
		if t == "" {
			t = "user"
		}
		f.OptionalSubjectFilter = &v1.SubjectFilter{SubjectType: t, OptionalSubjectId: q.Subject.ID}
	}
	req := &v1.ReadRelationshipsRequest{Consistency: e.consistency(), RelationshipFilter: f}
	if q.Page.Limit > 0 {
		req.OptionalLimit = uint32(q.Page.Limit)
	}
	if q.Page.Token != "" {
		req.OptionalCursor = &v1.Cursor{Token: q.Page.Token}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := e.c.ReadRelationships(ctx, req)
	if err != nil {
		return nil, "", fmt.Errorf("spicedb: %w", err)
	}
	var out []authz.Tuple
	var cursor string
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("spicedb: %w", err)
		}
		rel := resp.GetRelationship()
		cursor = resp.GetAfterResultCursor().GetToken()
		tu := authz.Tuple{
			Subject:  authz.Entity{Type: rel.GetSubject().GetObject().GetObjectType(), ID: rel.GetSubject().GetObject().GetObjectId()},
			Relation: rel.GetRelation(),
			Resource: authz.Entity{Type: rel.GetResource().GetObjectType(), ID: rel.GetResource().GetObjectId()},
		}
		if at := rel.GetOptionalExpiresAt(); at != nil {
			tu.Expires = at.AsTime()
		}
		out = append(out, tu)
	}
	if q.Page.Limit <= 0 || len(out) < q.Page.Limit {
		return out, "", nil
	}
	return out, cursor, nil
}

func parentRel(child, parent authz.Entity) *v1.Relationship {
	return &v1.Relationship{Resource: object(child), Relation: ParentRelation, Subject: &v1.SubjectReference{Object: object(parent)}}
}

func (e *Engine) SetParent(ctx context.Context, child, parent authz.Entity) error {
	return e.writeRel(ctx, v1.RelationshipUpdate_OPERATION_TOUCH, parentRel(child, parent))
}

func (e *Engine) DeleteParent(ctx context.Context, child, parent authz.Entity) error {
	return e.writeRel(ctx, v1.RelationshipUpdate_OPERATION_DELETE, parentRel(child, parent))
}

func (e *Engine) Parents(ctx context.Context, child authz.Entity) ([]authz.Entity, error) {
	var out []authz.Entity
	q := authz.TupleQuery{Relation: ParentRelation, Resource: child, Page: authz.Page{Limit: MaxList}}
	for {
		ts, next, err := e.Tuples(ctx, q)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			out = append(out, t.Subject)
		}
		if next == "" {
			return out, nil
		}
		q.Page.Token = next
	}
}
