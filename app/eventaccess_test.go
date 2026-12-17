package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/webview"
)

type readers map[string]bool

func (r readers) Allow(context.Context, kernel.Principal, string) error {
	return errors.New("no global grant")
}

func (r readers) AllowOn(_ context.Context, p kernel.Principal, permission string, res kernel.Resource) error {
	if r[p.ID+" "+permission+" "+res.Type+":"+res.ID] {
		return nil
	}
	return errors.New("not on this resource")
}

func listen(a *App, who context.Context) <-chan string {
	heard := make(chan string, 16)
	a.addSenderAs(who, func(b []byte) {
		var m webview.Message
		_ = json.Unmarshal(b, &m)
		heard <- m.Name
	})
	return heard
}

func (a *App) addSender(write func([]byte)) int {
	return a.addSenderAs(inProcess(context.Background()), write)
}

func remote(id string) context.Context {
	return caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: id})
}

func heardBefore(t *testing.T, heard <-chan string, fence string) []string {
	t.Helper()
	var got []string
	for {
		select {
		case name := <-heard:
			if name == fence {
				return got
			}
			got = append(got, name)
		case <-time.After(2 * time.Second):
			t.Fatalf("no %s after %v", fence, got)
		}
	}
}

func TestAnEventReachesOnlyThoseWhoMayReadItsResource(t *testing.T) {
	a := desktop(t, readers{"ana conn.read connection:a": true})
	a.EventRule("conn:changed", kernel.Rule{Permission: "conn.read", Resource: kernel.ResourceRef{Type: "connection", Field: "connection_id"}})
	listeners := map[string]<-chan string{
		"ana":     listen(a, remote("ana")),
		"bo":      listen(a, remote("bo")),
		"window":  listen(a, caller(context.Background(), kernel.ViaIPC, LocalPrincipal())),
		"in-proc": listen(a, inProcess(context.Background())),
		"unnamed": listen(a, kernel.WithVia(context.Background(), kernel.ViaWebSocket)),
	}
	a.Emit("conn:changed", map[string]string{"connection_id": "a"})
	a.EmitFor("conn:status", nil, "conn.read", kernel.Resource{Type: "connection", ID: "a"})
	a.Emit("conn:changed", map[string]string{"connection_id": "b"})
	a.Emit("conn:changed", map[string]string{"other": "a"})
	a.Emit("tick", nil)
	want := map[string]int{"ana": 2, "bo": 0, "window": 4, "in-proc": 4, "unnamed": 0}
	for who, heard := range listeners {
		if got := heardBefore(t, heard, "tick"); len(got) != want[who] {
			t.Errorf("%s heard %v, want %d events", who, got, want[who])
		}
	}
}

type grantEngine struct {
	mu      sync.Mutex
	roles   []authz.Role
	grants  []authz.Tuple
	parents map[string][]authz.Entity
}

func entityKey(e authz.Entity) string { return e.Type + ":" + e.ID }

func sameGrant(a, b authz.Tuple) bool {
	return entityKey(a.Subject) == entityKey(b.Subject) && a.Relation == b.Relation && entityKey(a.Resource) == entityKey(b.Resource)
}

func (e *grantEngine) Check(_ context.Context, r authz.Request) (authz.Decision, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	on := []authz.Entity{r.Resource}
	for i := 0; i < len(on); i++ {
		for _, g := range e.grants {
			if entityKey(g.Subject) != entityKey(r.Subject) || entityKey(g.Resource) != entityKey(on[i]) {
				continue
			}
			for _, role := range e.roles {
				if role.Name == g.Relation && slices.Contains(role.Permissions, r.Action) {
					return authz.Decision{Allow: true, Reason: role.Name}, nil
				}
			}
		}
		on = append(on, e.parents[entityKey(on[i])]...)
	}
	return authz.Decision{}, nil
}

func (e *grantEngine) Grant(_ context.Context, t authz.Tuple) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.grants = append(e.grants, t)
	return nil
}

func (e *grantEngine) Revoke(_ context.Context, t authz.Tuple) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.grants = slices.DeleteFunc(e.grants, func(g authz.Tuple) bool { return sameGrant(g, t) })
	return nil
}

func (e *grantEngine) Tuples(context.Context, authz.TupleQuery) ([]authz.Tuple, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.grants), "", nil
}

func (e *grantEngine) SetParent(_ context.Context, child, parent authz.Entity) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.ContainsFunc(e.parents[entityKey(child)], func(p authz.Entity) bool { return entityKey(p) == entityKey(parent) }) {
		e.parents[entityKey(child)] = append(e.parents[entityKey(child)], parent)
	}
	return nil
}

func (e *grantEngine) DeleteParent(_ context.Context, child, parent authz.Entity) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.parents[entityKey(child)] = slices.DeleteFunc(e.parents[entityKey(child)], func(p authz.Entity) bool { return entityKey(p) == entityKey(parent) })
	return nil
}

func (e *grantEngine) Parents(_ context.Context, child authz.Entity) ([]authz.Entity, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.parents[entityKey(child)]), nil
}

func TestAGrantChangeIsSeenByTheNextEvent(t *testing.T) {
	roles := []authz.Role{{Name: "viewer", Permissions: []string{"conn.read"}}}
	engine := &grantEngine{roles: roles, parents: map[string][]authz.Entity{}}
	a, err := New(Options{URL: "scorix://app/index.html", Authz: Authz{Engine: engine, Roles: roles}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.startAuthz(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	a.EventRule("conn:changed", kernel.Rule{Permission: "conn.read", Resource: kernel.ResourceRef{Type: "connection", Field: "id"}})
	bo := listen(a, remote("bo"))
	changed := func(id string) []string {
		a.Emit("conn:changed", map[string]string{"id": id})
		a.Emit("tick", nil)
		return heardBefore(t, bo, "tick")
	}
	if got := changed("a"); len(got) != 0 {
		t.Fatalf("bo heard %v before any grant", got)
	}
	ctx := context.Background()
	grant := authz.Tuple{Subject: authz.Entity{Type: "user", ID: "bo"}, Relation: "viewer", Resource: authz.Entity{Type: "connection", ID: "a"}}
	if err := a.Authz().Writer().Grant(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if got := changed("a"); len(got) != 1 {
		t.Fatalf("bo heard %v right after the grant, want the event", got)
	}
	if err := a.Authz().Writer().Revoke(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if got := changed("a"); len(got) != 0 {
		t.Fatalf("bo heard %v right after the revoke", got)
	}
	group := authz.Entity{Type: "group", ID: "g"}
	if err := a.Authz().Writer().Grant(ctx, authz.Tuple{Subject: grant.Subject, Relation: "viewer", Resource: group}); err != nil {
		t.Fatal(err)
	}
	if got := changed("b"); len(got) != 0 {
		t.Fatalf("bo heard %v about a connection outside the group", got)
	}
	h := a.Authz().Hierarchy()
	if err := h.SetParent(ctx, authz.Entity{Type: "connection", ID: "b"}, group); err != nil {
		t.Fatal(err)
	}
	if got := changed("b"); len(got) != 1 {
		t.Fatalf("bo heard %v once connection:b joined the group bo reads", got)
	}
}

func TestAnEventForOnePrincipalReachesOnlyTheirFrontends(t *testing.T) {
	a := desktop(t, readers{})
	listeners := map[string]<-chan string{
		"ana":      listen(a, remote("ana")),
		"ana-tab2": listen(a, remote("ana")),
		"bo":       listen(a, remote("bo")),
		"window":   listen(a, caller(context.Background(), kernel.ViaIPC, LocalPrincipal())),
		"unnamed":  listen(a, kernel.WithVia(context.Background(), kernel.ViaWebSocket)),
	}
	if n := a.EmitToPrincipal(kernel.Principal{Kind: kernel.User, ID: "ana"}, "notice", nil); n != 2 {
		t.Fatalf("reached %d frontends, want ana's 2", n)
	}
	a.Emit("tick", nil)
	want := map[string]int{"ana": 1, "ana-tab2": 1, "bo": 0, "window": 0, "unnamed": 0}
	for who, heard := range listeners {
		if got := heardBefore(t, heard, "tick"); len(got) != want[who] {
			t.Errorf("%s heard %v, want %d events", who, got, want[who])
		}
	}
}
