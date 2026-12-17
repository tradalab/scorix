// Package openfga is an authz.Engine that asks an OpenFGA store over its HTTP API: check,
// batch-check, list-objects, and write and read for tuples. A subject is "<type>:<id>", an
// action is the relation and a resource is the object "<type>:<id>".
package openfga

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/internal/remote"
)

// DefaultMaxBatch is OpenFGA's default maxChecksPerBatchCheck.
const DefaultMaxBatch = 50

// DefaultMaxListResults is OpenFGA's default listObjectsMaxResults.
const DefaultMaxListResults = 1000

// ReasonNoRelation is the reason of a denial for an action the model has no relation for.
const ReasonNoRelation = "no_relation"

// Options says which store to ask. ModelID pins the authorization model, else the latest is
// used; Consistency is sent as the consistency preference when set. MaxBatch and MaxListResults
// must match the server's settings. Relation maps an action to a relation, the action itself when nil.
type Options struct {
	URL            string
	StoreID        string
	ModelID        string
	HTTPClient     *http.Client
	Header         http.Header
	HeaderFunc     func(ctx context.Context, h http.Header)
	Token          string
	Consistency    string
	MaxBatch       int
	MaxListResults int
	Relation       func(action, typ string) string
	Global         authz.Entity
}

// Engine is an authz.Engine, Batcher, Lister and Writer over one OpenFGA store. A request
// without a resource asks about Options.Global, global:global when zero.
type Engine struct {
	c remote.Client
	o Options
}

var (
	_ authz.Engine    = (*Engine)(nil)
	_ authz.Batcher   = (*Engine)(nil)
	_ authz.Lister    = (*Engine)(nil)
	_ authz.Writer    = (*Engine)(nil)
	_ authz.Hierarchy = (*Engine)(nil)
)

// ParentRelation is the relation a child resource names its parent by, as testdata/model.fga
// defines it: the tuple <parent type>:<id> parent <child type>:<id>.
const ParentRelation = "parent"

// New is an Engine; o.URL and o.StoreID are required.
func New(o Options) (*Engine, error) {
	c, err := remote.New("openfga", o.URL)
	if err != nil {
		return nil, err
	}
	if o.StoreID == "" {
		return nil, errors.New("openfga: Options.StoreID is empty")
	}
	c.HTTP, c.Header, c.HeaderFunc, c.Token = o.HTTPClient, o.Header, o.HeaderFunc, o.Token
	if o.MaxBatch <= 0 {
		o.MaxBatch = DefaultMaxBatch
	}
	if o.MaxListResults <= 0 {
		o.MaxListResults = DefaultMaxListResults
	}
	if o.Global.Type == "" {
		o.Global = authz.Entity{Type: "global", ID: "global"}
	}
	return &Engine{c: c, o: o}, nil
}

type tupleKey struct {
	User     string `json:"user"`
	Relation string `json:"relation"`
	Object   string `json:"object"`
}

func ref(e authz.Entity) (string, error) {
	if e.Type == "" || e.ID == "" || strings.Contains(e.Type, ":") {
		return "", fmt.Errorf("openfga: %q:%q is not a type and an id", e.Type, e.ID)
	}
	return e.Type + ":" + e.ID, nil
}

func parse(s string) (authz.Entity, error) {
	typ, id, ok := strings.Cut(s, ":")
	if !ok || typ == "" || id == "" {
		return authz.Entity{}, fmt.Errorf("openfga: %q is not <type>:<id>", s)
	}
	return authz.Entity{Type: typ, ID: id}, nil
}

func (e *Engine) relation(action, typ string) string {
	if e.o.Relation != nil {
		return e.o.Relation(action, typ)
	}
	return action
}

func (e *Engine) key(r authz.Request) (tupleKey, error) {
	user, err := ref(r.Subject)
	if err != nil {
		return tupleKey{}, err
	}
	res := r.Resource
	if res.Type == "" {
		res = e.o.Global
	}
	object, err := ref(res)
	if err != nil {
		return tupleKey{}, err
	}
	return tupleKey{User: user, Relation: e.relation(r.Action, res.Type), Object: object}, nil
}

func (e *Engine) body(m map[string]any) map[string]any {
	if e.o.ModelID != "" {
		m["authorization_model_id"] = e.o.ModelID
	}
	if e.o.Consistency != "" {
		m["consistency"] = e.o.Consistency
	}
	return m
}

func (e *Engine) url(op string) string {
	return e.c.Path("stores", e.o.StoreID, op)
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func noRelation(code, message string) bool {
	return code == "validation_error" && strings.Contains(message, "relation '") && strings.HasSuffix(message, "not found")
}

func noRelationErr(err error) bool {
	var se *remote.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadRequest {
		return false
	}
	var a apiError
	if remote.Decode(se.Body, &a) != nil {
		return false
	}
	return noRelation(a.Code, a.Message)
}

// Check is the store's check of r. An action the model has no relation for is a denial with
// ReasonNoRelation.
func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	k, err := e.key(r)
	if err != nil {
		return authz.Decision{}, err
	}
	m := map[string]any{"tuple_key": k}
	if len(r.Context) > 0 {
		m["context"] = r.Context
	}
	var res struct {
		Allowed *bool `json:"allowed"`
	}
	if err := e.c.Do(ctx, http.MethodPost, e.url("check"), e.body(m), "", &res); err != nil {
		if noRelationErr(err) {
			return authz.Decision{Reason: ReasonNoRelation}, nil
		}
		return authz.Decision{}, err
	}
	if res.Allowed == nil {
		return authz.Decision{}, errors.New("openfga: the check answer has no allowed")
	}
	return authz.Decision{Allow: *res.Allowed}, nil
}

type checkItem struct {
	TupleKey      tupleKey       `json:"tuple_key"`
	Context       map[string]any `json:"context,omitempty"`
	CorrelationID string         `json:"correlation_id"`
}

// CheckMany is batch-check in calls of at most MaxBatch checks, each correlated by its index.
func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	out := make([]authz.Decision, len(rs))
	for start := 0; start < len(rs); start += e.o.MaxBatch {
		chunk := rs[start:min(start+e.o.MaxBatch, len(rs))]
		items := make([]checkItem, len(chunk))
		for i, r := range chunk {
			k, err := e.key(r)
			if err != nil {
				return nil, err
			}
			items[i] = checkItem{TupleKey: k, Context: r.Context, CorrelationID: strconv.Itoa(i)}
		}
		var res struct {
			Result map[string]struct {
				Allowed *bool `json:"allowed"`
				Error   *struct {
					InputError    string `json:"input_error"`
					InternalError string `json:"internal_error"`
					Message       string `json:"message"`
				} `json:"error"`
			} `json:"result"`
		}
		if err := e.c.Do(ctx, http.MethodPost, e.url("batch-check"), e.body(map[string]any{"checks": items}), "", &res); err != nil {
			return nil, err
		}
		if len(res.Result) != len(items) {
			return nil, fmt.Errorf("openfga: asked %d checks, answered %d", len(items), len(res.Result))
		}
		for i := range chunk {
			got, ok := res.Result[strconv.Itoa(i)]
			switch {
			case !ok:
				return nil, fmt.Errorf("openfga: no answer for check %d", start+i)
			case got.Error != nil && (got.Error.InputError != "" || got.Error.InternalError != "" || got.Error.Message != ""):
				if noRelation(got.Error.InputError, got.Error.Message) {
					out[start+i] = authz.Decision{Reason: ReasonNoRelation}
					continue
				}
				return nil, fmt.Errorf("openfga: check %d: %s%s: %s", start+i, got.Error.InputError, got.Error.InternalError, got.Error.Message)
			case got.Allowed == nil:
				return nil, fmt.Errorf("openfga: check %d has no allowed", start+i)
			}
			out[start+i] = authz.Decision{Allow: *got.Allowed}
		}
	}
	return out, nil
}

// List is list-objects, sorted and paged here: the token is an offset into it. A result as
// long as MaxListResults may be cut short by the server, so it is an error.
func (e *Engine) List(ctx context.Context, subject authz.Entity, action, typ string, page authz.Page) ([]string, authz.Page, error) {
	user, err := ref(subject)
	if err != nil {
		return nil, authz.Page{}, err
	}
	from := 0
	if page.Token != "" {
		if from, err = strconv.Atoi(page.Token); err != nil || from < 0 {
			return nil, authz.Page{}, fmt.Errorf("openfga: page token %q", page.Token)
		}
	}
	var res struct {
		Objects *[]string `json:"objects"`
	}
	m := map[string]any{"type": typ, "relation": e.relation(action, typ), "user": user, "context": authz.CallContext(ctx)}
	if err := e.c.Do(ctx, http.MethodPost, e.url("list-objects"), e.body(m), "", &res); err != nil {
		if noRelationErr(err) {
			return nil, authz.Page{}, nil
		}
		return nil, authz.Page{}, err
	}
	if res.Objects == nil {
		return nil, authz.Page{}, errors.New("openfga: the list-objects answer has no objects")
	}
	if len(*res.Objects) >= e.o.MaxListResults {
		return nil, authz.Page{}, fmt.Errorf("openfga: list-objects returned %d objects, its limit, so the list may be cut short", len(*res.Objects))
	}
	ids := make([]string, 0, len(*res.Objects))
	for _, o := range *res.Objects {
		ent, err := parse(o)
		if err != nil {
			return nil, authz.Page{}, err
		}
		if ent.Type != typ {
			return nil, authz.Page{}, fmt.Errorf("openfga: listed %s, got %s", typ, o)
		}
		ids = append(ids, ent.ID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if from >= len(ids) {
		return nil, authz.Page{}, nil
	}
	to := len(ids)
	if page.Limit > 0 && from+page.Limit < to {
		to = from + page.Limit
	}
	var next authz.Page
	if to < len(ids) {
		next = authz.Page{Token: strconv.Itoa(to), Limit: page.Limit}
	}
	return ids[from:to], next, nil
}

func tupleOf(t authz.Tuple) (tupleKey, error) {
	user, err := ref(t.Subject)
	if err != nil {
		return tupleKey{}, err
	}
	object, err := ref(t.Resource)
	if err != nil {
		return tupleKey{}, err
	}
	if t.Relation == "" {
		return tupleKey{}, errors.New("openfga: a tuple without a relation")
	}
	return tupleKey{User: user, Relation: t.Relation, Object: object}, nil
}

// Grant writes t; writing a tuple the store already has is not an error.
func (e *Engine) Grant(ctx context.Context, t authz.Tuple) error {
	if !t.Expires.IsZero() {
		return fmt.Errorf("openfga: %w: a tuple has no expiry; model one as a condition on the relation", authz.ErrNoExpiry)
	}
	k, err := tupleOf(t)
	if err != nil {
		return err
	}
	m := map[string]any{"writes": map[string]any{"tuple_keys": []tupleKey{k}, "on_duplicate": "ignore"}}
	if e.o.ModelID != "" {
		m["authorization_model_id"] = e.o.ModelID
	}
	return e.c.Do(ctx, http.MethodPost, e.url("write"), m, "", nil)
}

// Revoke deletes t; deleting a tuple the store lacks is not an error.
func (e *Engine) Revoke(ctx context.Context, t authz.Tuple) error {
	k, err := tupleOf(t)
	if err != nil {
		return err
	}
	m := map[string]any{"deletes": map[string]any{"tuple_keys": []tupleKey{k}, "on_missing": "ignore"}}
	if e.o.ModelID != "" {
		m["authorization_model_id"] = e.o.ModelID
	}
	return e.c.Do(ctx, http.MethodPost, e.url("write"), m, "", nil)
}

func matches(want, got authz.Entity) bool {
	return (want.Type == "" || want.Type == got.Type) && (want.ID == "" || want.ID == got.ID)
}

// Tuples reads the store. A query naming a resource type is filtered by the server; any other
// is filtered here over pages of the whole store, so a page may hold fewer than its limit.
func (e *Engine) Tuples(ctx context.Context, q authz.TupleQuery) ([]authz.Tuple, string, error) {
	limit := q.Page.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	var key *tupleKey
	if q.Resource.Type != "" {
		k := tupleKey{Relation: q.Relation, Object: q.Resource.Type + ":" + q.Resource.ID}
		if q.Subject.Type != "" && q.Subject.ID != "" {
			k.User = q.Subject.Type + ":" + q.Subject.ID
		}
		if q.Resource.ID != "" || k.User != "" {
			key = &k
		}
	}
	token := q.Page.Token
	var out []authz.Tuple
	for range 100 {
		m := map[string]any{"page_size": limit}
		if key != nil {
			m["tuple_key"] = key
		}
		if token != "" {
			m["continuation_token"] = token
		}
		if e.o.Consistency != "" {
			m["consistency"] = e.o.Consistency
		}
		var res struct {
			Tuples *[]struct {
				Key tupleKey `json:"key"`
			} `json:"tuples"`
			ContinuationToken string `json:"continuation_token"`
		}
		if err := e.c.Do(ctx, http.MethodPost, e.url("read"), m, "", &res); err != nil {
			return nil, "", err
		}
		if res.Tuples == nil {
			return nil, "", errors.New("openfga: the read answer has no tuples")
		}
		for _, t := range *res.Tuples {
			s, err := parse(t.Key.User)
			if err != nil {
				return nil, "", err
			}
			r, err := parse(t.Key.Object)
			if err != nil {
				return nil, "", err
			}
			if matches(q.Subject, s) && matches(q.Resource, r) && (q.Relation == "" || q.Relation == t.Key.Relation) {
				out = append(out, authz.Tuple{Subject: s, Relation: t.Key.Relation, Resource: r})
			}
		}
		token = res.ContinuationToken
		if token == "" || len(out) > 0 {
			break
		}
	}
	return out, token, nil
}

func parentTuple(child, parent authz.Entity) authz.Tuple {
	return authz.Tuple{Subject: parent, Relation: ParentRelation, Resource: child}
}

func (e *Engine) SetParent(ctx context.Context, child, parent authz.Entity) error {
	return e.Grant(ctx, parentTuple(child, parent))
}

func (e *Engine) DeleteParent(ctx context.Context, child, parent authz.Entity) error {
	return e.Revoke(ctx, parentTuple(child, parent))
}

func (e *Engine) Parents(ctx context.Context, child authz.Entity) ([]authz.Entity, error) {
	if _, err := ref(child); err != nil {
		return nil, err
	}
	var out []authz.Entity
	q := authz.TupleQuery{Relation: ParentRelation, Resource: child}
	for range 100 {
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
	return nil, errors.New("openfga: too many parents to read")
}
