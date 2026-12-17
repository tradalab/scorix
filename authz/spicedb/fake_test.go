package spicedb

import (
	"context"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
)

const fakeToken = "test"

type fake struct {
	v1.UnimplementedPermissionsServiceServer

	mu          sync.Mutex
	m           authztest.Model
	conditional map[string]bool
	revision    int
	seen        []*v1.Consistency
	afterWrite  func(token string)
	lookedUp    []*v1.LookupResourcesRequest
}

func newFake(m authztest.Model) *fake {
	f := &fake{conditional: map[string]bool{}}
	for _, r := range m.Roles {
		perms := make([]string, len(r.Permissions))
		for i, p := range r.Permissions {
			perms[i] = Permission(p)
		}
		f.m.Roles = append(f.m.Roles, authz.Role{Name: r.Name, Permissions: perms})
	}
	f.m.Tuples = slices.Clone(m.Tuples)
	f.m.Parents = slices.Clone(m.Parents)
	return f
}

func authorized(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	if !slices.Contains(md.Get("authorization"), "Bearer "+fakeToken) {
		return status.Error(codes.Unauthenticated, "no preshared key")
	}
	return nil
}

func unknown(perm string) error {
	st, _ := status.New(codes.FailedPrecondition, "permission "+perm+" not found").WithDetails(&errdetails.ErrorInfo{
		Reason: v1.ErrorReason_ERROR_REASON_UNKNOWN_RELATION_OR_PERMISSION.String(),
		Domain: "authzed.com",
	})
	return st.Err()
}

func (f *fake) known(perm string) bool {
	for _, r := range f.m.Roles {
		if slices.Contains(r.Permissions, perm) {
			return true
		}
	}
	return false
}

func entityOf(o *v1.ObjectReference) authz.Entity {
	return authz.Entity{Type: o.GetObjectType(), ID: o.GetObjectId()}
}

func (f *fake) decide(res *v1.ObjectReference, perm string, sub *v1.SubjectReference) (v1.CheckPermissionResponse_Permissionship, error) {
	if !f.known(perm) {
		return 0, unknown(perm)
	}
	if f.conditional[sub.GetObject().GetObjectId()] {
		return v1.CheckPermissionResponse_PERMISSIONSHIP_CONDITIONAL_PERMISSION, nil
	}
	if f.m.Allows(authz.Request{Subject: entityOf(sub.GetObject()), Action: perm, Resource: entityOf(res)}) {
		return v1.CheckPermissionResponse_PERMISSIONSHIP_HAS_PERMISSION, nil
	}
	return v1.CheckPermissionResponse_PERMISSIONSHIP_NO_PERMISSION, nil
}

func (f *fake) token() *v1.ZedToken {
	return &v1.ZedToken{Token: strings.Repeat("z", f.revision+1)}
}

func (f *fake) CheckPermission(ctx context.Context, r *v1.CheckPermissionRequest) (*v1.CheckPermissionResponse, error) {
	if err := authorized(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, r.GetConsistency())
	p, err := f.decide(r.GetResource(), r.GetPermission(), r.GetSubject())
	if err != nil {
		return nil, err
	}
	return &v1.CheckPermissionResponse{Permissionship: p, CheckedAt: f.token()}, nil
}

func (f *fake) CheckBulkPermissions(ctx context.Context, r *v1.CheckBulkPermissionsRequest) (*v1.CheckBulkPermissionsResponse, error) {
	if err := authorized(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &v1.CheckBulkPermissionsResponse{CheckedAt: f.token()}
	for _, it := range r.GetItems() {
		pair := &v1.CheckBulkPermissionsPair{Request: it}
		p, err := f.decide(it.GetResource(), it.GetPermission(), it.GetSubject())
		if err != nil {
			pair.Response = &v1.CheckBulkPermissionsPair_Error{Error: status.Convert(err).Proto()}
		} else {
			pair.Response = &v1.CheckBulkPermissionsPair_Item{Item: &v1.CheckBulkPermissionsResponseItem{Permissionship: p}}
		}
		resp.Pairs = append(resp.Pairs, pair)
	}
	return resp, nil
}

func (f *fake) LookupResources(r *v1.LookupResourcesRequest, s grpc.ServerStreamingServer[v1.LookupResourcesResponse]) error {
	if err := authorized(s.Context()); err != nil {
		return err
	}
	f.mu.Lock()
	f.lookedUp = append(f.lookedUp, r)
	ids := f.m.Visible(entityOf(r.GetSubject().GetObject()), r.GetPermission(), r.GetResourceObjectType())
	known := f.known(r.GetPermission())
	f.mu.Unlock()
	if !known {
		return unknown(r.GetPermission())
	}
	after := r.GetOptionalCursor().GetToken()
	sent := uint32(0)
	for _, id := range ids {
		if id <= after {
			continue
		}
		if r.GetOptionalLimit() > 0 && sent == r.GetOptionalLimit() {
			break
		}
		if err := s.Send(&v1.LookupResourcesResponse{
			ResourceObjectId:  id,
			Permissionship:    v1.LookupPermissionship_LOOKUP_PERMISSIONSHIP_HAS_PERMISSION,
			AfterResultCursor: &v1.Cursor{Token: id},
		}); err != nil {
			return err
		}
		sent++
	}
	return nil
}

func (f *fake) WriteRelationships(ctx context.Context, r *v1.WriteRelationshipsRequest) (*v1.WriteRelationshipsResponse, error) {
	if err := authorized(ctx); err != nil {
		return nil, err
	}
	f.mu.Lock()
	for _, u := range r.GetUpdates() {
		rel := u.GetRelationship()
		t := authz.Tuple{Subject: entityOf(rel.GetSubject().GetObject()), Relation: rel.GetRelation(), Resource: entityOf(rel.GetResource())}
		if at := rel.GetOptionalExpiresAt(); at != nil {
			t.Expires = at.AsTime()
		}
		if t.Relation == ParentRelation {
			p := authztest.Parent{Child: t.Resource, Parent: t.Subject}
			f.m.Parents = slices.DeleteFunc(f.m.Parents, func(q authztest.Parent) bool { return reflect.DeepEqual(p, q) })
			if u.GetOperation() != v1.RelationshipUpdate_OPERATION_DELETE {
				f.m.Parents = append(f.m.Parents, p)
			}
			continue
		}
		same := func(x authz.Tuple) bool {
			return x.Subject.Type == t.Subject.Type && x.Subject.ID == t.Subject.ID && x.Relation == t.Relation &&
				x.Resource.Type == t.Resource.Type && x.Resource.ID == t.Resource.ID
		}
		f.m.Tuples = slices.DeleteFunc(f.m.Tuples, same)
		if u.GetOperation() != v1.RelationshipUpdate_OPERATION_DELETE {
			f.m.Tuples = append(f.m.Tuples, t)
		}
	}
	f.revision++
	written, after := f.token(), f.afterWrite
	f.mu.Unlock()
	if after != nil {
		after(written.GetToken())
	}
	return &v1.WriteRelationshipsResponse{WrittenAt: written}, nil
}

func (f *fake) ReadRelationships(r *v1.ReadRelationshipsRequest, s grpc.ServerStreamingServer[v1.ReadRelationshipsResponse]) error {
	if err := authorized(s.Context()); err != nil {
		return err
	}
	q := r.GetRelationshipFilter()
	f.mu.Lock()
	tuples := slices.Clone(f.m.Tuples)
	for _, p := range f.m.Parents {
		tuples = append(tuples, authz.Tuple{Subject: p.Parent, Relation: ParentRelation, Resource: p.Child})
	}
	f.mu.Unlock()
	for _, t := range tuples {
		sf := q.GetOptionalSubjectFilter()
		if q.GetResourceType() != "" && t.Resource.Type != q.GetResourceType() ||
			q.GetOptionalResourceId() != "" && t.Resource.ID != q.GetOptionalResourceId() ||
			q.GetOptionalRelation() != "" && t.Relation != q.GetOptionalRelation() ||
			sf != nil && (t.Subject.Type != sf.GetSubjectType() || sf.GetOptionalSubjectId() != "" && t.Subject.ID != sf.GetOptionalSubjectId()) {
			continue
		}
		if err := s.Send(&v1.ReadRelationshipsResponse{Relationship: relationship(t)}); err != nil {
			return err
		}
	}
	return nil
}

func serve(t *testing.T, f *fake, o Options) *Engine {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	v1.RegisterPermissionsServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	o.Endpoint, o.Insecure = "passthrough:///bufnet", true
	if o.Token == "" {
		o.Token = fakeToken
	}
	o.DialOptions = append(o.DialOptions, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return lis.DialContext(ctx)
	}))
	e, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}
