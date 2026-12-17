package openfga

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/kernel"
)

const store = "01STORE"

var relations = []string{"admin", "reader", "parent", "connection.read", "connection.write", "group.read"}

type fga struct {
	mu      sync.Mutex
	m       authztest.Model
	batches []int
	auth    []string
}

func entity(s string) authz.Entity {
	typ, id, _ := strings.Cut(s, ":")
	return authz.Entity{Type: typ, ID: id}
}

func invalid(w http.ResponseWriter, msg string) {
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": "validation_error", "message": msg})
}

func (f *fga) allowed(k tupleKey) (bool, string) {
	if !slices.Contains(relations, k.Relation) {
		typ, _, _ := strings.Cut(k.Object, ":")
		return false, fmt.Sprintf("invalid relation: relation '%s#%s' not found", typ, k.Relation)
	}
	return f.m.Allows(authz.Request{Subject: entity(k.User), Action: k.Relation, Resource: entity(k.Object)}), ""
}

func (f *fga) stored() []tupleKey {
	var out []tupleKey
	for _, t := range f.m.Tuples {
		out = append(out, tupleKey{User: t.Subject.Type + ":" + t.Subject.ID, Relation: t.Relation, Object: t.Resource.Type + ":" + t.Resource.ID})
	}
	for _, p := range f.m.Parents {
		out = append(out, tupleKey{User: p.Parent.Type + ":" + p.Parent.ID, Relation: "parent", Object: p.Child.Type + ":" + p.Child.ID})
	}
	return out
}

func (f *fga) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	op, ok := strings.CutPrefix(r.URL.Path, "/stores/"+store+"/")
	if !ok || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	switch op {
	case "check":
		var req struct {
			TupleKey *tupleKey `json:"tuple_key"`
		}
		if json.Unmarshal(raw, &req) != nil || req.TupleKey == nil {
			invalid(w, "tuple_key is required")
			return
		}
		ok, msg := f.allowed(*req.TupleKey)
		if msg != "" {
			invalid(w, msg)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allowed": ok, "resolution": ""})
	case "batch-check":
		var req struct {
			Checks []checkItem `json:"checks"`
		}
		if json.Unmarshal(raw, &req) != nil || len(req.Checks) == 0 {
			invalid(w, "checks is required")
			return
		}
		if len(req.Checks) > DefaultMaxBatch {
			invalid(w, "too many checks")
			return
		}
		f.batches = append(f.batches, len(req.Checks))
		result := map[string]any{}
		for _, c := range req.Checks {
			if _, dup := result[c.CorrelationID]; dup || c.CorrelationID == "" {
				invalid(w, "duplicate or empty correlation_id")
				return
			}
			ok, msg := f.allowed(c.TupleKey)
			if msg != "" {
				result[c.CorrelationID] = map[string]any{"error": map[string]string{"input_error": "validation_error", "message": msg}}
				continue
			}
			result[c.CorrelationID] = map[string]any{"allowed": ok}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	case "list-objects":
		var req struct {
			Type, Relation, User string
		}
		if json.Unmarshal(raw, &req) != nil || req.Type == "" || req.User == "" {
			invalid(w, "type, relation and user are required")
			return
		}
		objects := []string{}
		for _, id := range f.m.Visible(entity(req.User), req.Relation, req.Type) {
			objects = append(objects, req.Type+":"+id)
		}
		slices.Reverse(objects)
		_ = json.NewEncoder(w).Encode(map[string]any{"objects": objects})
	case "write":
		var req struct {
			Writes *struct {
				TupleKeys []tupleKey `json:"tuple_keys"`
			} `json:"writes"`
			Deletes *struct {
				TupleKeys []tupleKey `json:"tuple_keys"`
			} `json:"deletes"`
		}
		if json.Unmarshal(raw, &req) != nil {
			invalid(w, "bad body")
			return
		}
		if req.Writes != nil {
			for _, k := range req.Writes.TupleKeys {
				if k.Relation == "parent" {
					p := authztest.Parent{Child: entity(k.Object), Parent: entity(k.User)}
					if !slices.ContainsFunc(f.m.Parents, func(q authztest.Parent) bool { return reflect.DeepEqual(p, q) }) {
						f.m.Parents = append(f.m.Parents, p)
					}
					continue
				}
				f.m.Tuples = append(f.m.Tuples, authz.Tuple{Subject: entity(k.User), Relation: k.Relation, Resource: entity(k.Object)})
			}
		}
		if req.Deletes != nil {
			for _, k := range req.Deletes.TupleKeys {
				f.m.Parents = slices.DeleteFunc(slices.Clone(f.m.Parents), func(p authztest.Parent) bool {
					return k.Relation == "parent" && reflect.DeepEqual(p, authztest.Parent{Child: entity(k.Object), Parent: entity(k.User)})
				})
				f.m.Tuples = slices.DeleteFunc(slices.Clone(f.m.Tuples), func(t authz.Tuple) bool {
					return reflect.DeepEqual(t, authz.Tuple{Subject: entity(k.User), Relation: k.Relation, Resource: entity(k.Object)})
				})
			}
		}
		_, _ = w.Write([]byte(`{}`))
	case "read":
		var req struct {
			TupleKey          *tupleKey `json:"tuple_key"`
			PageSize          int       `json:"page_size"`
			ContinuationToken string    `json:"continuation_token"`
		}
		if json.Unmarshal(raw, &req) != nil || req.PageSize < 0 || req.PageSize > 100 {
			invalid(w, "bad body")
			return
		}
		all := f.stored()
		if k := req.TupleKey; k != nil {
			all = slices.DeleteFunc(all, func(t tupleKey) bool {
				return (k.User != "" && t.User != k.User) || (k.Relation != "" && t.Relation != k.Relation) ||
					(strings.HasSuffix(k.Object, ":") && !strings.HasPrefix(t.Object, k.Object)) ||
					(!strings.HasSuffix(k.Object, ":") && t.Object != k.Object)
			})
		}
		from, _ := strconv.Atoi(req.ContinuationToken)
		size := req.PageSize
		if size == 0 {
			size = 50
		}
		to := min(from+size, len(all))
		next := ""
		if to < len(all) {
			next = strconv.Itoa(to)
		}
		tuples := []map[string]any{}
		for _, k := range all[min(from, len(all)):to] {
			tuples = append(tuples, map[string]any{"key": k, "timestamp": "2026-12-10T00:00:00Z"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tuples": tuples, "continuation_token": next})
	default:
		http.NotFound(w, r)
	}
}

func serve(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTheEngineHoldsTheSharedModel(t *testing.T) {
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine {
		e, err := New(Options{URL: serve(t, &fga{m: authztest.Model{Roles: m.Roles}}), StoreID: store})
		if err != nil {
			t.Fatal(err)
		}
		load(t, e, m)
		return e
	})
}

func TestAParentLinkWrittenAsATupleReachesTheChild(t *testing.T) {
	authztest.RunHierarchy(t, func(t *testing.T, m authztest.Model) authz.Engine {
		e, err := New(Options{URL: serve(t, &fga{m: authztest.Model{Roles: m.Roles}}), StoreID: store})
		if err != nil {
			t.Fatal(err)
		}
		load(t, e, m)
		return e
	})
}

func load(t *testing.T, e *Engine, m authztest.Model) {
	t.Helper()
	ctx := context.Background()
	for _, tu := range m.Tuples {
		if err := e.Grant(ctx, tu); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range m.Parents {
		if err := e.Grant(ctx, authz.Tuple{Subject: p.Parent, Relation: "parent", Resource: p.Child}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBatchesStayWithinTheLimitAndKeepTheirOrder(t *testing.T) {
	f := &fga{m: authztest.Shared}
	e, _ := New(Options{URL: serve(t, f), StoreID: store})
	var rs []authz.Request
	for i := range 120 {
		id := "a"
		if i%2 == 1 {
			id = "c"
		}
		rs = append(rs, authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: id}})
	}
	ds, err := e.CheckMany(context.Background(), rs)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range ds {
		if d.Allow != (i%2 == 0) {
			t.Errorf("request %d: allow %v", i, d.Allow)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !reflect.DeepEqual(f.batches, []int{50, 50, 20}) {
		t.Fatalf("batches %v, want 50, 50, 20", f.batches)
	}
}

func TestAnActionTheModelLacksIsADenialNotAnError(t *testing.T) {
	e, _ := New(Options{URL: serve(t, &fga{m: authztest.Shared}), StoreID: store})
	ctx := context.Background()
	r := authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "connection.delete", Resource: authz.Entity{Type: "connection", ID: "a"}}
	if d, err := e.Check(ctx, r); err != nil || d.Allow || d.Reason != ReasonNoRelation {
		t.Fatalf("Check = %+v %v", d, err)
	}
	if ds, err := e.CheckMany(ctx, []authz.Request{r, r}); err != nil || ds[0].Allow || ds[1].Reason != ReasonNoRelation {
		t.Fatalf("CheckMany = %+v %v", ds, err)
	}
	if ids, _, err := e.List(ctx, r.Subject, r.Action, "connection", authz.Page{}); err != nil || len(ids) != 0 {
		t.Fatalf("List = %v %v", ids, err)
	}
}

func TestARequestWithoutAResourceAsksAboutTheGlobalObject(t *testing.T) {
	var object string
	e, _ := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TupleKey tupleKey `json:"tuple_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		object = req.TupleKey.Object
		_, _ = w.Write([]byte(`{"allowed":true}`))
	})), StoreID: store})
	d, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "use"})
	if err != nil || !d.Allow || object != "global:global" {
		t.Fatalf("Check = %+v %v on %q", d, err, object)
	}
}

func TestTheModelIDConsistencyAndTokenAreSent(t *testing.T) {
	var body map[string]any
	var auth string
	e, _ := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"allowed":false}`))
	})), StoreID: store, ModelID: "01MODEL", Consistency: "HIGHER_CONSISTENCY", Token: "k1"})
	_, err := e.Check(context.Background(), authz.Request{Subject: authz.Entity{Type: "user", ID: "ana"}, Action: "a", Resource: authz.Entity{Type: "t", ID: "1"}, Context: map[string]any{"ip": "10.0.0.1"}})
	if err != nil || auth != "Bearer k1" || body["authorization_model_id"] != "01MODEL" || body["consistency"] != "HIGHER_CONSISTENCY" {
		t.Fatalf("sent %v with %q: %v", body, auth, err)
	}
	if c, _ := body["context"].(map[string]any); c["ip"] != "10.0.0.1" {
		t.Fatalf("context %v", body["context"])
	}
}

func answering(t *testing.T, status int, body string) *Engine {
	e, err := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})), StoreID: store, MaxListResults: 3})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestAnythingButAClearAnswerIsAnError(t *testing.T) {
	ana := authz.Entity{Type: "user", ID: "ana"}
	req := authz.Request{Subject: ana, Action: "connection.read", Resource: authz.Entity{Type: "connection", ID: "a"}}
	ctx := context.Background()
	for name, a := range map[string]struct {
		status int
		body   string
	}{
		"a 500":            {500, `{"allowed":true}`},
		"a 401":            {401, `{"code":"unauthenticated"}`},
		"another 400":      {400, `{"code":"validation_error","message":"type 'x' not found"}`},
		"no allowed":       {200, `{"resolution":""}`},
		"allowed a string": {200, `{"allowed":"true"}`},
	} {
		if d, err := answering(t, a.status, a.body).Check(ctx, req); err == nil {
			t.Errorf("Check, %s = %+v", name, d)
		}
	}
	for name, body := range map[string]string{
		"a short map":          `{"result":{"0":{"allowed":true}}}`,
		"a wrong id":           `{"result":{"0":{"allowed":true},"7":{"allowed":true}}}`,
		"an item error":        `{"result":{"0":{"allowed":true},"1":{"error":{"internal_error":"deadline_exceeded","message":"timeout"}}}}`,
		"an item sans allowed": `{"result":{"0":{"allowed":true},"1":{}}}`,
	} {
		if ds, err := answering(t, 200, body).CheckMany(ctx, []authz.Request{req, req}); err == nil {
			t.Errorf("CheckMany, %s = %+v", name, ds)
		}
	}
	for name, body := range map[string]string{
		"no objects":         `{}`,
		"another type":       `{"objects":["group:g"]}`,
		"not type:id":        `{"objects":["a"]}`,
		"as many as the cap": `{"objects":["connection:a","connection:b","connection:c"]}`,
	} {
		if ids, _, err := answering(t, 200, body).List(ctx, ana, "connection.read", "connection", authz.Page{}); err == nil {
			t.Errorf("List, %s = %v", name, ids)
		}
	}
	if _, _, err := answering(t, 200, `{"continuation_token":""}`).Tuples(ctx, authz.TupleQuery{}); err == nil {
		t.Error("Tuples without tuples succeeded")
	}
	if err := answering(t, 400, `{"code":"validation_error"}`).Grant(ctx, authz.Tuple{Subject: ana, Relation: "admin", Resource: req.Resource}); err == nil {
		t.Error("a refused Grant succeeded")
	}
}

func TestEntitiesMustHaveATypeAndAnID(t *testing.T) {
	e := answering(t, 200, `{"allowed":true}`)
	ctx := context.Background()
	if d, err := e.Check(ctx, authz.Request{Subject: authz.Entity{ID: "ana"}, Action: "a", Resource: authz.Entity{Type: "t", ID: "1"}}); err == nil {
		t.Errorf("a subject without type: %+v", d)
	}
	if err := e.Grant(ctx, authz.Tuple{Subject: authz.Entity{Type: "user", ID: "ana"}, Relation: "admin", Resource: authz.Entity{Type: "t"}}); err == nil {
		t.Error("a tuple on a resource without id was written")
	}
}

func TestNewNeedsAStore(t *testing.T) {
	if _, err := New(Options{URL: "http://fga:8080"}); err == nil {
		t.Fatal("no StoreID was accepted")
	}
}

func TestAnExpiringGrantIsRefusedSinceAnOpenFGATupleCannotExpire(t *testing.T) {
	f := &fga{m: authztest.Model{Roles: authztest.Shared.Roles}}
	e, err := New(Options{URL: serve(t, f), StoreID: store})
	if err != nil {
		t.Fatal(err)
	}
	tu := authz.Tuple{Subject: authz.Entity{Type: "user", ID: "ana"}, Relation: "reader", Resource: authz.Entity{Type: "connection", ID: "a"}, Expires: time.Now().Add(time.Hour)}
	if err := e.Grant(context.Background(), tu); !errors.Is(err, authz.ErrNoExpiry) {
		t.Fatalf("Grant = %v, want ErrNoExpiry", err)
	}
	if len(f.m.Tuples) != 0 {
		t.Fatalf("the refused grant was written: %+v", f.m.Tuples)
	}
}

func TestListObjectsSendsTheCallContextAsCheckDoes(t *testing.T) {
	var body map[string]any
	e, _ := New(Options{URL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"objects":[]}`))
	})), StoreID: store})
	ctx := kernel.Enter(kernel.WithVia(context.Background(), kernel.ViaMCP), "/acme.Docs/List", kernel.Principal{Kind: kernel.User, ID: "ana"})
	if _, _, err := e.List(ctx, authz.Entity{Type: "user", ID: "ana"}, "connection.read", "connection", authz.Page{}); err != nil {
		t.Fatal(err)
	}
	if c, _ := body["context"].(map[string]any); c["procedure"] != "/acme.Docs/List" || c["via"] != string(kernel.ViaMCP) {
		t.Fatalf("context %v", body["context"])
	}
}
