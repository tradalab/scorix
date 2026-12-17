// Package opa is an authz.Engine that asks Open Policy Agent over its REST API: the Data API
// for a decision and the Compile API, as UCAST, for a listing filter. A missing or non-boolean
// decision is an error, never an allow.
package opa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/internal/remote"
	"github.com/tradalab/scorix/kernel"
)

// UCAST is the Accept header the Compile API answers with expanded UCAST conditions.
const UCAST = "application/vnd.opa.ucast.all+json"

const maxDepth = 32

// Options says where OPA is and which rules decide. Decision is the data path of the rule
// given an authz.Request as input, such as "scorix/authz/allow"; Filter is the path of the
// rule to compile for listings, and without it Plan asks the caller to check each row.
type Options struct {
	URL        string
	HTTPClient *http.Client
	Header     http.Header
	HeaderFunc func(ctx context.Context, h http.Header)
	Token      string
	Decision   string
	Filter     string
	Unknowns   []string
}

// Engine is an authz.Engine and Planner over one OPA.
type Engine struct {
	c remote.Client
	o Options
}

var (
	_ authz.Engine  = (*Engine)(nil)
	_ authz.Planner = (*Engine)(nil)
)

// New is an Engine; o.URL and o.Decision are required.
func New(o Options) (*Engine, error) {
	c, err := remote.New("opa", o.URL)
	if err != nil {
		return nil, err
	}
	if strings.Trim(o.Decision, "/") == "" {
		return nil, errors.New("opa: Options.Decision names no rule")
	}
	c.HTTP, c.Header, c.HeaderFunc, c.Token = o.HTTPClient, o.Header, o.HeaderFunc, o.Token
	return &Engine{c: c, o: o}, nil
}

// Check sends r as input. The rule's result is a boolean, or an object with a boolean allow and
// an optional string reason; that object is the Decision's Context.
func (e *Engine) Check(ctx context.Context, r authz.Request) (authz.Decision, error) {
	var res struct {
		Result json.RawMessage `json:"result"`
	}
	if err := e.c.Do(ctx, http.MethodPost, e.c.Path("v1/data", e.o.Decision), map[string]any{"input": r}, "", &res); err != nil {
		return authz.Decision{}, err
	}
	if len(res.Result) == 0 {
		return authz.Decision{}, fmt.Errorf("opa: %s is undefined for this input", e.o.Decision)
	}
	var allow bool
	if err := json.Unmarshal(res.Result, &allow); err == nil {
		return authz.Decision{Allow: allow}, nil
	}
	var obj struct {
		Allow  *bool  `json:"allow"`
		Reason string `json:"reason"`
	}
	var whole map[string]any
	if err := json.Unmarshal(res.Result, &obj); err != nil || obj.Allow == nil || json.Unmarshal(res.Result, &whole) != nil {
		return authz.Decision{}, fmt.Errorf("opa: %s is neither a boolean nor an object with a boolean allow", e.o.Decision)
	}
	return authz.Decision{Allow: *obj.Allow, Reason: obj.Reason, Context: whole}, nil
}

// Plan compiles Options.Filter with subject, action and a resource of typ as input. A field keeps
// its whole path, such as "row.owner", as the attribute, for the caller's sqlfilter cols to map;
// a condition with no kernel.Cond form, such as lt or a field compared with a field, is a check.
func (e *Engine) Plan(ctx context.Context, subject authz.Entity, action, typ string) (kernel.Filter, error) {
	if strings.Trim(e.o.Filter, "/") == "" {
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	}
	input := map[string]any{"subject": subject, "action": action, "resource": map[string]any{"type": typ}}
	if cc := authz.CallContext(ctx); len(cc) > 0 {
		input["context"] = cc
	}
	body := map[string]any{"input": input}
	if len(e.o.Unknowns) > 0 {
		body["unknowns"] = e.o.Unknowns
	}
	var res struct {
		Result *struct {
			Query any `json:"query"`
		} `json:"result"`
	}
	if err := e.c.Do(ctx, http.MethodPost, e.c.Path("v1/compile", e.o.Filter), body, UCAST, &res); err != nil {
		return kernel.Filter{}, err
	}
	if res.Result == nil || res.Result.Query == nil {
		return kernel.Filter{Kind: kernel.FilterNever}, nil
	}
	node, ok := res.Result.Query.(map[string]any)
	if !ok {
		return kernel.Filter{}, fmt.Errorf("opa: the compiled query is not a UCAST object")
	}
	if len(node) == 0 {
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	}
	c, err := ucast(node, 0)
	if errors.Is(err, remote.ErrUnsupported) {
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	}
	if err != nil {
		return kernel.Filter{}, err
	}
	return kernel.Filter{Kind: kernel.FilterCond, Cond: &c}, nil
}

func ucast(node map[string]any, depth int) (kernel.Cond, error) {
	if depth > maxDepth {
		return kernel.Cond{}, fmt.Errorf("%w: nested over %d levels", remote.ErrUnsupported, maxDepth)
	}
	op, _ := node["operator"].(string)
	switch node["type"] {
	case "compound":
		items, ok := node["value"].([]any)
		if !ok || len(items) == 0 {
			return kernel.Cond{}, fmt.Errorf("opa: compound %q without conditions", op)
		}
		args := make([]kernel.Cond, len(items))
		for i, it := range items {
			child, ok := it.(map[string]any)
			if !ok {
				return kernel.Cond{}, fmt.Errorf("opa: compound %q holds a non-object", op)
			}
			c, err := ucast(child, depth+1)
			if err != nil {
				return kernel.Cond{}, err
			}
			args[i] = c
		}
		switch op {
		case "and":
			return kernel.Cond{Op: kernel.CondAnd, Args: args}, nil
		case "or":
			return kernel.Cond{Op: kernel.CondOr, Args: args}, nil
		case "not":
			if len(args) > 1 {
				args = []kernel.Cond{{Op: kernel.CondAnd, Args: args}}
			}
			return kernel.Cond{Op: kernel.CondNot, Args: args}, nil
		}
		return kernel.Cond{}, fmt.Errorf("%w: compound operator %q", remote.ErrUnsupported, op)
	case "field":
		field, _ := node["field"].(string)
		if field == "" {
			return kernel.Cond{}, fmt.Errorf("opa: a field condition without a field")
		}
		attr := field
		switch op {
		case "eq", "ne":
			v, err := remote.Scalar(node["value"])
			if err != nil {
				return kernel.Cond{}, err
			}
			cop := kernel.CondEq
			if op == "ne" {
				cop = kernel.CondNe
			}
			return kernel.Cond{Op: cop, Attr: attr, Value: v}, nil
		case "in":
			list, ok := node["value"].([]any)
			if !ok {
				return kernel.Cond{}, fmt.Errorf("opa: in on %s without a list", field)
			}
			vs, err := remote.Scalars(list)
			if err != nil {
				return kernel.Cond{}, err
			}
			return kernel.Cond{Op: kernel.CondIn, Attr: attr, Values: vs}, nil
		}
		return kernel.Cond{}, fmt.Errorf("%w: field operator %q", remote.ErrUnsupported, op)
	}
	return kernel.Cond{}, fmt.Errorf("%w: node type %v", remote.ErrUnsupported, node["type"])
}
