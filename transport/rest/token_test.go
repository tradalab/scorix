package rest

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/pat"
)

type readOnlyTokens struct{}

func (readOnlyTokens) Lookup(context.Context, [32]byte) (pat.Grant, error) {
	return pat.Grant{Principal: ana, Scopes: []string{"doc.read"}}, nil
}

func (readOnlyTokens) Used(context.Context, [32]byte, time.Time) {}

func TestATokensScopesHoldOnEveryTransport(t *testing.T) {
	token, _, err := pat.New("scx")
	if err != nil {
		t.Fatal(err)
	}
	everything := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })
	opt := Options{Auth: pat.Authenticator{Prefix: "scx", Store: readOnlyTokens{}}, Policy: everything}
	bearer := http.Header{"Authorization": {"Bearer " + token}}
	read := serve(t, opt, Route{Method: "GET", Path: "/x", Rule: kernel.Rule{Permission: "doc.read", Effect: kernel.EffectReadonly}}, echo)
	if code, body := do(t, read, "GET", "/x", "", bearer); code != 200 {
		t.Fatalf("a read-only token could not read: %d %s", code, body)
	}
	write := serve(t, opt, Route{Method: "POST", Path: "/x", Rule: kernel.Rule{Permission: "doc.write", Effect: kernel.EffectMutating}}, echo)
	if code, body := do(t, write, "POST", "/x", "{}", bearer); code != 403 {
		t.Fatalf("a read-only token made a mutating call: %d %s", code, body)
	}
}
