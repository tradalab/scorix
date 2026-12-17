package connect

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/resourcetest"
	"github.com/tradalab/scorix/transport/internal/testpb"
)

const getDocs = "/acme.Docs/Get"

func signedIn(at time.Time) kernel.Authenticator {
	return kernel.AuthenticatorFunc(func(ctx context.Context, _ kernel.Call) (context.Context, error) {
		return kernel.WithAuthInfo(kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.User, ID: "ana"}), kernel.AuthInfo{AuthTime: at}), nil
	})
}

func docs(t *testing.T, opt Options, rule kernel.Rule, fn func(context.Context, *testpb.Thing) (*testpb.Docs, error)) func(id string) (*testpb.Docs, error) {
	t.Helper()
	if opt.Auth == nil {
		opt.Auth = signedIn(time.Now())
	}
	m := mux(t, opt)
	Unary(m, getDocs, rule, fn)
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	c := connect.NewClient[testpb.Thing, testpb.Docs](http.DefaultClient, srv.URL+getDocs)
	return func(id string) (*testpb.Docs, error) {
		res, err := c.CallUnary(context.Background(), connect.NewRequest(&testpb.Thing{Id: id}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
}

func none(context.Context, *testpb.Thing) (*testpb.Docs, error) { return &testpb.Docs{}, nil }

func TestAResourceRuleChecksTheRequestedResource(t *testing.T) {
	get := docs(t, Options{Policy: &resourcetest.Policy{Grants: []string{"doc:1"}}}, resourcetest.Read, none)
	if _, err := get("1"); err != nil {
		t.Fatalf("granted doc: %v", err)
	}
	if _, err := get("2"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("other doc: %v", err)
	}
}

func TestHideDeniedAnswersNotFound(t *testing.T) {
	get := docs(t, Options{Policy: &resourcetest.Policy{}}, resourcetest.Hidden, none)
	if _, err := get("2"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("%v, want not found", err)
	}
}

func TestAMaxAgeRuleAsksForStepUpWhenTheSignInIsOld(t *testing.T) {
	rule := kernel.Rule{MaxAge: time.Minute}
	if _, err := docs(t, Options{Auth: signedIn(time.Now().Add(-time.Hour))}, rule, none)("1"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("old sign-in: %v", err)
	}
	if _, err := docs(t, Options{Auth: signedIn(time.Now())}, rule, none)("1"); err != nil {
		t.Fatalf("fresh sign-in: %v", err)
	}
}

func TestAListRuleHandsTheHandlerAFilter(t *testing.T) {
	var got kernel.Filter
	plan := kernel.Filter{Kind: kernel.FilterIDs, IDs: []string{"1", "3"}}
	get := docs(t, Options{Policy: &resourcetest.Policy{Plan: plan}}, resourcetest.List, func(ctx context.Context, _ *testpb.Thing) (*testpb.Docs, error) {
		got, _ = kernel.FilterFrom(ctx)
		return &testpb.Docs{}, nil
	})
	if _, err := get(""); err != nil {
		t.Fatal(err)
	}
	if got.Kind != plan.Kind || !slices.Equal(got.IDs, plan.IDs) {
		t.Fatalf("filter %+v, want %+v", got, plan)
	}
}

func TestAListThatCannotBePlannedIsFilteredAfterTheRead(t *testing.T) {
	pol := &resourcetest.Policy{Grants: []string{"doc:1", "doc:3"}, Plan: kernel.Filter{Kind: kernel.FilterCheck}}
	get := docs(t, Options{Policy: pol}, resourcetest.List, func(context.Context, *testpb.Thing) (*testpb.Docs, error) {
		return &testpb.Docs{
			Children: []*testpb.Nested{{Name: "a"}},
			Docs:     []*testpb.Doc{{Id: "1"}, {Id: "2"}, {Id: "3"}},
		}, nil
	})
	out, err := get("")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range out.Docs {
		ids = append(ids, d.Id)
	}
	if !slices.Equal(ids, []string{"1", "3"}) || len(out.Children) != 1 || pol.Batches() != 1 {
		t.Fatalf("docs %v, children %d, batches %d", ids, len(out.Children), pol.Batches())
	}
}

func streamedDocs() *testpb.Docs {
	return &testpb.Docs{Docs: []*testpb.Doc{{Id: "1"}, {Id: "2"}, {Id: "3"}}}
}

func docIDs(d *testpb.Docs) []string {
	var ids []string
	for _, doc := range d.GetDocs() {
		ids = append(ids, doc.Id)
	}
	return ids
}

func TestAListingOverAClientOrBidiStreamIsFilteredAfterTheRead(t *testing.T) {
	pol := &resourcetest.Policy{Grants: []string{"doc:1", "doc:3"}, Plan: kernel.Filter{Kind: kernel.FilterCheck}}
	m := mux(t, Options{Auth: signedIn(time.Now()), Policy: pol})
	ClientStream(m, join, resourcetest.List, func(context.Context, func() (*testpb.Thing, error)) (*testpb.Docs, error) {
		return streamedDocs(), nil
	})
	BidiStream(m, chat, resourcetest.List, func(_ context.Context, _ func() (*testpb.Thing, error), send func(*testpb.Docs) error) error {
		return send(streamedDocs())
	})
	srv := tlsServer(t, m)
	none := func() (*testpb.Thing, error) { return nil, io.EOF }
	got, err := CallClientStream[testpb.Thing, testpb.Docs](context.Background(), dialed(srv, false), join, none)
	if err != nil || !slices.Equal(docIDs(got), []string{"1", "3"}) {
		t.Fatalf("client stream = %v, %v", docIDs(got), err)
	}
	var sent []string
	err = CallBidiStream(context.Background(), dialed(srv, false), chat, none, func(d *testpb.Docs) error {
		sent = append(sent, docIDs(d)...)
		return nil
	})
	if err != nil || !slices.Equal(sent, []string{"1", "3"}) {
		t.Fatalf("bidi stream = %v, %v", sent, err)
	}
}
