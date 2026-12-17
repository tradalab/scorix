// Package authzen is an authz.Engine that asks an OpenID AuthZEN 1.0 policy decision point:
// evaluation, boxcarred evaluations and resource search. Any answer short of a clear
// decision is an error, which the authz.Authorizer turns into a denial.
package authzen

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/internal/remote"
)

// Entity is an AuthZEN subject or resource.
type Entity = authz.Entity

// Action is an AuthZEN action.
type Action struct {
	Name       string         `json:"name"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Request is one AuthZEN access evaluation request as sent on the wire.
type Request struct {
	Subject  Entity         `json:"subject"`
	Action   Action         `json:"action"`
	Resource Entity         `json:"resource"`
	Context  map[string]any `json:"context,omitempty"`
}

// Wire is r as an AuthZEN request: the action becomes {"name": r.Action}.
func Wire(r authz.Request) Request {
	return Request{Subject: r.Subject, Action: Action{Name: r.Action}, Resource: r.Resource, Context: r.Context}
}

// Options says where the decision point is and how to reach it. URL is its base, under which
// /access/v1/... lives; Token is sent as a bearer token, Header and HeaderFunc on every call.
type Options struct {
	URL        string
	HTTPClient *http.Client
	Header     http.Header
	HeaderFunc func(ctx context.Context, h http.Header)
	Token      string
}

// Metadata is the PDP metadata published at /.well-known/authzen-configuration.
type Metadata struct {
	PolicyDecisionPoint       string   `json:"policy_decision_point"`
	AccessEvaluationEndpoint  string   `json:"access_evaluation_endpoint"`
	AccessEvaluationsEndpoint string   `json:"access_evaluations_endpoint,omitempty"`
	SearchSubjectEndpoint     string   `json:"search_subject_endpoint,omitempty"`
	SearchActionEndpoint      string   `json:"search_action_endpoint,omitempty"`
	SearchResourceEndpoint    string   `json:"search_resource_endpoint,omitempty"`
	Capabilities              []string `json:"capabilities,omitempty"`
}

// Engine is an authz.Engine and Batcher over a decision point.
type Engine struct {
	c           remote.Client
	evaluation  string
	evaluations string
}

// SearchEngine is an Engine whose decision point also searches resources: an authz.Lister.
type SearchEngine struct {
	*Engine
	search string
}

var (
	_ authz.Engine  = (*Engine)(nil)
	_ authz.Batcher = (*Engine)(nil)
	_ authz.Lister  = (*SearchEngine)(nil)
)

// New is an Engine on the endpoints the spec names under o.URL.
func New(o Options) (*Engine, error) {
	c, err := client(o)
	if err != nil {
		return nil, err
	}
	return &Engine{c: c, evaluation: c.Base + "/access/v1/evaluation", evaluations: c.Base + "/access/v1/evaluations"}, nil
}

// NewSearch is New that also lists through o.URL's /access/v1/search/resource.
func NewSearch(o Options) (*SearchEngine, error) {
	e, err := New(o)
	if err != nil {
		return nil, err
	}
	return &SearchEngine{Engine: e, search: e.c.Base + "/access/v1/search/resource"}, nil
}

// Discover reads o.URL's metadata and is an Engine on the endpoints it names: a SearchEngine
// when it has search_resource_endpoint. Metadata for another PDP identifier is an error.
func Discover(ctx context.Context, o Options) (authz.Engine, error) {
	c, err := client(o)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(o.URL)
	u.Path = "/.well-known/authzen-configuration" + strings.TrimSuffix(u.Path, "/")
	u.RawPath = ""
	var m Metadata
	if err := c.Do(ctx, http.MethodGet, u.String(), nil, "", &m); err != nil {
		return nil, err
	}
	if m.PolicyDecisionPoint != o.URL {
		return nil, fmt.Errorf("authzen: metadata names decision point %q, not %q", m.PolicyDecisionPoint, o.URL)
	}
	if m.AccessEvaluationEndpoint == "" {
		return nil, fmt.Errorf("authzen: metadata has no access_evaluation_endpoint")
	}
	e := &Engine{c: c, evaluation: m.AccessEvaluationEndpoint, evaluations: m.AccessEvaluationsEndpoint}
	if m.SearchResourceEndpoint != "" {
		return &SearchEngine{Engine: e, search: m.SearchResourceEndpoint}, nil
	}
	return e, nil
}

func client(o Options) (remote.Client, error) {
	c, err := remote.New("authzen", o.URL)
	if err != nil {
		return c, err
	}
	c.HTTP, c.Header, c.HeaderFunc, c.Token = o.HTTPClient, o.Header, o.HeaderFunc, o.Token
	return c, nil
}

type decision struct {
	Decision *bool          `json:"decision"`
	Context  map[string]any `json:"context,omitempty"`
}

func (d decision) result() (authz.Decision, error) {
	if d.Decision == nil {
		return authz.Decision{}, fmt.Errorf("authzen: the answer has no decision")
	}
	out := authz.Decision{Allow: *d.Decision, Context: d.Context}
	admin, user := reasonText(d.Context["reason_admin"]), reasonText(d.Context["reason_user"])
	legacy, _ := d.Context["reason"].(string)
	out.Reason = cmp.Or(admin, legacy, user)
	if user != "" {
		out.Params = map[string]string{"reason_user": user}
	}
	return out, nil
}

func reasonText(v any) string {
	m, _ := v.(map[string]any)
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	return e.Evaluate(ctx, Wire(r))
}

// Evaluate asks for the decision on r.
func (e *Engine) Evaluate(ctx context.Context, r Request) (authz.Decision, error) {
	var d decision
	if err := e.c.Do(ctx, http.MethodPost, e.evaluation, r, "", &d); err != nil {
		return authz.Decision{}, err
	}
	return d.result()
}

func (e *Engine) CheckMany(ctx context.Context, rs []authz.Request) ([]authz.Decision, error) {
	wire := make([]Request, len(rs))
	for i, r := range rs {
		wire[i] = Wire(r)
	}
	return e.Evaluations(ctx, wire)
}

// Evaluations asks for the decisions on rs in one call with the execute_all semantic, or one
// call each when the decision point has no evaluations endpoint.
func (e *Engine) Evaluations(ctx context.Context, rs []Request) ([]authz.Decision, error) {
	out := make([]authz.Decision, len(rs))
	if len(rs) == 0 {
		return out, nil
	}
	if e.evaluations == "" {
		for i, r := range rs {
			d, err := e.Evaluate(ctx, r)
			if err != nil {
				return nil, err
			}
			out[i] = d
		}
		return out, nil
	}
	body := map[string]any{"evaluations": rs, "options": map[string]any{"evaluations_semantic": "execute_all"}}
	var res struct {
		Evaluations []decision `json:"evaluations"`
	}
	if err := e.c.Do(ctx, http.MethodPost, e.evaluations, body, "", &res); err != nil {
		return nil, err
	}
	if len(res.Evaluations) != len(rs) {
		return nil, fmt.Errorf("authzen: asked %d evaluations, answered %d", len(rs), len(res.Evaluations))
	}
	for i, d := range res.Evaluations {
		r, err := d.result()
		if err != nil {
			return nil, fmt.Errorf("authzen: evaluation %d: %w", i, err)
		}
		out[i] = r
	}
	return out, nil
}

type searchPage struct {
	Token string `json:"token,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

type typeOnly struct {
	Type string `json:"type"`
}

func (e *SearchEngine) List(ctx context.Context, subject authz.Entity, action, typ string, page authz.Page) ([]string, authz.Page, error) {
	body := struct {
		Subject  Entity         `json:"subject"`
		Action   Action         `json:"action"`
		Resource typeOnly       `json:"resource"`
		Context  map[string]any `json:"context,omitempty"`
		Page     *searchPage    `json:"page,omitempty"`
	}{Subject: subject, Action: Action{Name: action}, Resource: typeOnly{typ}, Context: authz.CallContext(ctx)}
	if page.Token != "" || page.Limit > 0 {
		body.Page = &searchPage{Token: page.Token, Limit: max(page.Limit, 0)}
	}
	var res struct {
		Page *struct {
			NextToken *string `json:"next_token"`
		} `json:"page"`
		Results *[]Entity `json:"results"`
	}
	if err := e.c.Do(ctx, http.MethodPost, e.search, body, "", &res); err != nil {
		return nil, authz.Page{}, err
	}
	if res.Results == nil {
		return nil, authz.Page{}, fmt.Errorf("authzen: the search answer has no results")
	}
	ids := make([]string, 0, len(*res.Results))
	for _, r := range *res.Results {
		if r.Type != typ || r.ID == "" {
			return nil, authz.Page{}, fmt.Errorf("authzen: searched for %s, got %s:%s", typ, r.Type, r.ID)
		}
		ids = append(ids, r.ID)
	}
	var next authz.Page
	if res.Page != nil {
		if res.Page.NextToken == nil {
			return nil, authz.Page{}, fmt.Errorf("authzen: the search answer has a page without next_token")
		}
		next = authz.Page{Token: *res.Page.NextToken, Limit: page.Limit}
	}
	return ids, next, nil
}
