package connect

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
)

const (
	getAccount   = "/test.Accounts/Get"
	watchAccount = "/test.Accounts/Watch"
	feedAccounts = "/test.Accounts/Feed"
)

var ownerOfA1 = kernel.PolicyFunc(func(ctx context.Context, _ kernel.Principal, _ string) error {
	f, ok := kernel.RequestFrom(ctx)
	if !ok {
		return errors.New("no request at admit time")
	}
	if id, _ := f.Field("id"); id != "a1" {
		return errors.New("only a1 is yours, not " + id)
	}
	return nil
})

func secretAccount(id string) *redactpb.Account {
	return &redactpb.Account{Id: id, Name: "ops", Password: "hunter2", Owner: &redactpb.Owner{Team: "core", Token: "owner-token"}}
}

func accountServer(t *testing.T, opt Options) string {
	t.Helper()
	m := mux(t, opt)
	rule := kernel.Rule{Permission: "account.read"}
	Unary(m, getAccount, rule, func(_ context.Context, in *redactpb.Account) (*redactpb.Account, error) {
		return secretAccount(in.Id), nil
	})
	ServerStream(m, watchAccount, rule, func(_ context.Context, in *redactpb.Account, send func(*redactpb.Account) error) error {
		return send(secretAccount(in.Id))
	})
	ClientStream(m, feedAccounts, kernel.Rule{}, func(ctx context.Context, recv func() (*redactpb.Account, error)) (*redactpb.Account, error) {
		if _, ok := kernel.RequestFrom(ctx); ok {
			return nil, errors.New("a client stream has no request at admit time")
		}
		return secretAccount("feed"), nil
	})
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTheGateSeesTheRequestOnEveryTransport(t *testing.T) {
	url := accountServer(t, Options{Auth: trustAll, Policy: ownerOfA1})
	get := connect.NewClient[redactpb.Account, redactpb.Account](http.DefaultClient, url+getAccount, connect.WithProtoJSON())
	if _, err := get.CallUnary(context.Background(), connect.NewRequest(&redactpb.Account{Id: "a1"})); err != nil {
		t.Fatalf("unary a1: %v", err)
	}
	if _, err := get.CallUnary(context.Background(), connect.NewRequest(&redactpb.Account{Id: "b2"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unary b2: %v", err)
	}
	watch := connect.NewClient[redactpb.Account, redactpb.Account](http.DefaultClient, url+watchAccount)
	for id, want := range map[string]bool{"a1": true, "b2": false} {
		st, err := watch.CallServerStream(context.Background(), connect.NewRequest(&redactpb.Account{Id: id}))
		if err != nil {
			t.Fatal(err)
		}
		got := st.Receive()
		if got != want {
			t.Fatalf("server stream %s: received %v, %v", id, got, st.Err())
		}
		_ = st.Close()
	}
}

func TestAWriteOnlyFieldNeverLeavesTheServer(t *testing.T) {
	url := accountServer(t, Options{Auth: trustAll, Policy: ownerOfA1})
	res, err := connect.NewClient[redactpb.Account, redactpb.Account](http.DefaultClient, url+getAccount).CallUnary(context.Background(), connect.NewRequest(&redactpb.Account{Id: "a1"}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Password != "" || res.Msg.Owner.Token != "" || res.Msg.Owner.Team != "core" {
		t.Fatalf("unary: %v", res.Msg)
	}
	st, err := connect.NewClient[redactpb.Account, redactpb.Account](http.DefaultClient, url+watchAccount).CallServerStream(context.Background(), connect.NewRequest(&redactpb.Account{Id: "a1"}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if !st.Receive() || st.Msg().Password != "" || st.Msg().Owner.Token != "" {
		t.Fatalf("server stream: %v %v", st.Msg(), st.Err())
	}
	feed := connect.NewClient[redactpb.Account, redactpb.Account](http.DefaultClient, url+feedAccounts).CallClientStream(context.Background())
	if err := feed.Send(&redactpb.Account{Id: "x"}); err != nil {
		t.Fatal(err)
	}
	out, err := feed.CloseAndReceive()
	if err != nil || out.Msg.Password != "" || out.Msg.Id != "feed" {
		t.Fatalf("client stream: %v %v", out, err)
	}
}
