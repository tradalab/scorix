package workload

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func legacyCall(procedure string, kv ...string) kernel.Call {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return kernel.Call{Procedure: procedure, Header: h}
}

func TestLegacyTakesTheSharedTokenAndTheActorItNames(t *testing.T) {
	var seen []string
	l := Legacy{Tokens: []string{"", "old", "new"}, ServiceOnly: map[string]bool{"/id.v1.Id/Resolve": true}, Seen: func(_ context.Context, p string) { seen = append(seen, p) }}
	ctx, err := l.Authenticate(context.Background(), legacyCall("/people.v1.People/Get", "X-Service-Token", "new", "X-User-Id", "u-1", "X-Org-Id", "o-9", "X-User-Name", "An%20Nguy%E1%BB%85n"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := kernel.PrincipalFrom(ctx)
	id, _ := LegacyFrom(ctx)
	if p != (kernel.Principal{Kind: kernel.User, ID: "u-1"}) || id.OrgID != "o-9" || id.Name != "An%20Nguy%E1%BB%85n" {
		t.Fatalf("%+v %+v", p, id)
	}
	ctx, err = l.Authenticate(context.Background(), legacyCall("/id.v1.Id/Resolve", "X-Service-Token", "old"))
	if p, _ := kernel.PrincipalFrom(ctx); err != nil || p.Kind != kernel.Service {
		t.Fatalf("service-only: %+v %v", p, err)
	}
	if len(seen) != 2 {
		t.Errorf("seen = %v", seen)
	}
}

func TestLegacyRefusesAWrongTokenAMissingActorAndAnEmptyTokenSet(t *testing.T) {
	l := Legacy{Tokens: []string{"s"}}
	for name, c := range map[string]struct {
		l    Legacy
		call kernel.Call
	}{
		"wrong":       {l, legacyCall("/a", "X-Service-Token", "x", "X-User-Id", "u")},
		"no actor":    {l, legacyCall("/a", "X-Service-Token", "s")},
		"none set":    {Legacy{Tokens: []string{""}}, legacyCall("/a", "X-Service-Token", "", "X-User-Id", "u")},
		"empty token": {Legacy{}, legacyCall("/a", "X-Service-Token", "anything", "X-User-Id", "u")},
	} {
		_, err := c.l.Authenticate(context.Background(), c.call)
		if name == "none set" {
			if !errors.Is(err, kernel.ErrNotMine) {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if fault.CodeOf(err) != fault.CodeUnauthenticated {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := l.Authenticate(context.Background(), legacyCall("/a")); !errors.Is(err, kernel.ErrNotMine) {
		t.Errorf("no header: %v", err)
	}
}
