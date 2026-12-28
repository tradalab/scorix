// Package mcp serves rpcs as Model Context Protocol tools over stateless Streamable HTTP:
// each POST carries one JSON-RPC message, and every tool call passes the same
// Authenticator as the rpc it runs and is reported to Audit.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/mcpcore"
	"github.com/tradalab/scorix/internal/slowbody"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/redact"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
	"github.com/tradalab/scorix/transport/internal/gate"
	"github.com/tradalab/scorix/transport/rest"
	"github.com/tradalab/scorix/validate"
	"github.com/tradalab/scorix/webreq"
)

// ProtocolVersions are the revisions initialize agrees on, newest first. Requests that carry their
// version in _meta, as 2026-07-28 does, are answered beside them on the same endpoint.
var ProtocolVersions = []string{"2025-06-18", "2025-03-26"}

const cacheFor = 5 * time.Minute

// Event is one tool call, reported after it ran or was refused.
type Event struct {
	Tool      string
	Procedure string
	Principal kernel.Principal
	// Arguments are the call's arguments as JSON with SECRET fields cleared and PII masked;
	// nil when they did not decode.
	Arguments json.RawMessage
	Duration  time.Duration
	Err       error
}

// Options apply to every tool of a Mux. Auth, Timeout and Audit are required.
type Options struct {
	Auth    kernel.Authenticator
	Timeout time.Duration
	Audit   func(ctx context.Context, e Event)
	// Observer sees every tool call; nil sees none.
	Observer kernel.Observer
	// Policy answers for every tool whose Rule names a permission.
	Policy kernel.Policy
	// Limiter counts the calls of every tool whose Rule sets Rates.
	Limiter kernel.Limiter
	// InFlight counts the running calls of every tool whose Rule sets Caps; nil counts this Mux's own.
	InFlight kernel.InFlight
	Name     string
	Version  string
	// Resource, when set, answers a refused call with where to get a token (RFC 9728).
	Resource *Resource
	// Origins are the browser origins that may call, beside Resource.URL's own; a request with
	// any other Origin header is refused with 403.
	Origins []string
	// MaxBody caps a message in bytes; a larger one gets 413. Zero means 4 MiB, below zero no cap. A message is
	// read into memory before its caller is known, so raise it with care.
	MaxBody int64
}

// Tool describes one rpc to an agent. InputSchema and OutputSchema are JSON Schema.
type Tool struct {
	Name         string
	Description  string
	Procedure    string
	InputSchema  json.RawMessage
	OutputSchema json.RawMessage
	ReadOnly     bool
	Idempotent   bool
	Destructive  bool
	Rule         kernel.Rule
}

type entry struct {
	Tool
	decode func(args json.RawMessage) (proto.Message, error)
	run    func(ctx context.Context, req proto.Message) (proto.Message, error)
}

type Mux struct {
	opt   Options
	tools []entry
}

func NewMux(opt Options) (*Mux, error) {
	switch {
	case opt.Auth == nil:
		return nil, errors.New("transport/mcp: Options.Auth is required")
	case opt.Timeout <= 0:
		return nil, errors.New("transport/mcp: Options.Timeout is required")
	case opt.Audit == nil:
		return nil, errors.New("transport/mcp: Options.Audit is required")
	case opt.Resource != nil && !absolute(opt.Resource.URL):
		return nil, errors.New("transport/mcp: Options.Resource.URL must be an absolute https or http URL")
	}
	if opt.InFlight == nil {
		opt.InFlight = kernel.NewMemoryInFlight()
	}
	return &Mux{opt: opt}, nil
}

// Register serves fn as tool t. It panics when t.Name is registered twice, or when t.Rule
// needs a Policy or Limiter the Mux lacks.
func Register[Req, Res any, PReq interface {
	*Req
	proto.Message
}, PRes interface {
	*Res
	proto.Message
}](m *Mux, t Tool, fn func(context.Context, *Req) (*Res, error)) {
	for _, e := range m.tools {
		if e.Name == t.Name {
			panic("transport/mcp: tool " + t.Name + " registered twice")
		}
	}
	if t.Rule.Permission != "" && m.opt.Policy == nil {
		panic("transport/mcp: tool " + t.Name + " needs " + t.Rule.Permission + " and the Mux has no Policy")
	}
	if len(t.Rule.Rates) > 0 && m.opt.Limiter == nil {
		panic("transport/mcp: tool " + t.Name + " limits its rate and the Mux has no Limiter")
	}
	m.tools = append(m.tools, entry{Tool: t,
		decode: func(args json.RawMessage) (proto.Message, error) {
			req := PReq(new(Req))
			if len(args) > 0 && string(args) != "null" {
				if err := protojson.Unmarshal(args, req); err != nil {
					return nil, &badArguments{err}
				}
			}
			return req, nil
		},
		run: func(ctx context.Context, req proto.Message) (proto.Message, error) {
			res, err := fn(ctx, (*Req)(req.(PReq)))
			if err != nil {
				return nil, err
			}
			return PRes(res), nil
		}})
}

type badArguments struct{ error }

type (
	request  = mcpcore.Request
	rpcError = mcpcore.RPCError
	response = mcpcore.Response
)

const (
	codeParse          = mcpcore.CodeParse
	codeInvalidRequest = mcpcore.CodeInvalidRequest
	codeMethodNotFound = mcpcore.CodeMethodNotFound
	codeInvalidParams  = mcpcore.CodeInvalidParams
	codeInternal       = -32603
)

func (m *Mux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "this MCP endpoint takes POST only", http.StatusMethodNotAllowed)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !m.allows(origin) {
		reply(w, http.StatusForbidden, response{JSONRPC: "2.0", Error: &rpcError{Code: codeInvalidRequest, Message: "origin " + origin + " may not call this MCP endpoint"}})
		return
	}
	r, bodyDone := slowbody.Until(w, r, time.Now().Add(m.opt.Timeout))
	defer bodyDone()
	raw, err := gate.ReadBody(r, m.opt.MaxBody)
	if errors.Is(err, slowbody.Err) {
		reply(w, http.StatusRequestTimeout, response{JSONRPC: "2.0", Error: &rpcError{Code: codeInvalidRequest, Message: err.Error()}})
		return
	}
	if big, ok := errors.AsType[gate.TooLarge](err); ok {
		reply(w, big.HTTPStatus(), response{JSONRPC: "2.0", Error: &rpcError{Code: codeInvalidRequest, Message: big.Error()}})
		return
	}
	if err != nil {
		reply(w, http.StatusBadRequest, response{JSONRPC: "2.0", Error: &rpcError{Code: codeInvalidRequest, Message: "the message is unreadable: " + err.Error()}})
		return
	}
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		reply(w, http.StatusBadRequest, response{JSONRPC: "2.0", Error: &rpcError{Code: codeParse, Message: "not a JSON-RPC message: " + err.Error()}})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		reply(w, http.StatusBadRequest, response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: codeInvalidRequest, Message: "a request needs jsonrpc 2.0 and a method"}})
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	ctx := kernel.WithAddress(r.Context(), webreq.Of(r).ClientIP)
	r = r.WithContext(ctx)
	res := response{JSONRPC: "2.0", ID: req.ID}
	meta := mcpcore.MetaOf(req.Params)
	header := traced(r.Header, meta)
	if meta.Modern() || r.Header.Get("MCP-Protocol-Version") == mcpcore.ModernVersion {
		m.serveModern(w, r, req, meta, header)
		return
	}
	switch req.Method {
	case "initialize":
		res.Result = m.initialize(req.Params)
	case "ping":
		res.Result = map[string]any{}
	case "tools/list":
		if _, err := gate.Authenticate(ctx, m.opt.Auth, kernel.Call{Header: header}); err != nil {
			m.refuse(w, req.ID, err)
			return
		}
		res.Result = map[string]any{"tools": m.descriptors()}
	case "tools/call":
		result, err := m.call(ctx, header, req.Params)
		if bad, ok := errors.AsType[*badCall](err); ok {
			res.Error = &rpcError{Code: codeInvalidParams, Message: bad.message}
			break
		}
		if err != nil {
			m.refuse(w, req.ID, err)
			return
		}
		res.Result = result
	default:
		res.Error = &rpcError{Code: codeMethodNotFound, Message: "unknown method: " + req.Method}
	}
	reply(w, http.StatusOK, res)
}

func (m *Mux) initialize(params json.RawMessage) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	version := ProtocolVersions[0]
	for _, v := range ProtocolVersions {
		if v == p.ProtocolVersion {
			version = v
		}
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": m.opt.Name, "version": m.opt.Version},
	}
}

func (m *Mux) descriptors() []map[string]any {
	out := make([]map[string]any, 0, len(m.tools))
	for _, t := range m.tools {
		d := map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
			"annotations": map[string]any{"readOnlyHint": t.ReadOnly, "idempotentHint": t.Idempotent, "destructiveHint": t.Destructive, "openWorldHint": false},
		}
		if len(t.OutputSchema) > 0 {
			d["outputSchema"] = t.OutputSchema
		}
		out = append(out, d)
	}
	return out
}

type badCall struct {
	message   string
	arguments bool
}

func (e *badCall) Error() string { return e.message }

func toolError(text string) map[string]any {
	return map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": text}}}
}

func (m *Mux) call(ctx context.Context, h http.Header, params json.RawMessage) (map[string]any, error) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &badCall{message: "tools/call params: " + err.Error()}
	}
	var t *entry
	for i := range m.tools {
		if m.tools[i].Name == p.Name {
			t = &m.tools[i]
		}
	}
	if t == nil {
		return nil, &badCall{message: "unknown tool: " + p.Name}
	}
	var err error
	ctx, done := kernel.Observe(kernel.WithVia(ctx, kernel.ViaMCP), m.opt.Observer, "mcp", kernel.Call{Procedure: t.Procedure, Header: h, Anonymous: t.Rule.Anonymous})
	defer scorixconnect.Settle(done, &err)
	ctx, cancel := context.WithTimeout(ctx, t.Rule.TimeoutOr(m.opt.Timeout))
	defer cancel()
	start := time.Now()
	if err = t.Rule.ThrottleAddress(ctx, m.opt.Limiter, t.Procedure); err != nil {
		m.opt.Audit(ctx, Event{Tool: t.Name, Procedure: t.Procedure, Duration: time.Since(start), Err: err})
		return nil, err
	}
	authed, err := gate.Authenticate(ctx, m.opt.Auth, kernel.Call{Procedure: t.Procedure, Header: h, Anonymous: t.Rule.Anonymous})
	if err != nil {
		m.opt.Audit(ctx, Event{Tool: t.Name, Procedure: t.Procedure, Duration: time.Since(start), Err: err})
		return nil, err
	}
	principal, _ := kernel.PrincipalFrom(authed)
	var args json.RawMessage
	var out proto.Message
	var refused error
	err = func() (err error) {
		defer scorixconnect.Settle(func(err error) {
			m.opt.Audit(authed, Event{Tool: t.Name, Procedure: t.Procedure, Principal: principal, Arguments: args, Duration: time.Since(start), Err: err})
		}, &err)
		req, err := t.decode(p.Arguments)
		if err != nil {
			return err
		}
		args, _ = rest.Marshal(redact.Log(req))
		authed = kernel.WithRequest(authed, kernel.ProtoFields(req))
		if err = t.Rule.ThrottleCaller(authed, m.opt.Limiter, t.Procedure, principal); err != nil {
			return err
		}
		if authed, err = t.Rule.AdmitRequest(authed, principal, m.opt.Policy); err != nil {
			refused = err
			return err
		}
		if err = validate.Message(req); err != nil {
			return err
		}
		release, err := t.Rule.Hold(authed, m.opt.InFlight, t.Procedure, principal)
		if err != nil {
			return err
		}
		defer release()
		if out, err = t.run(authed, req); err != nil {
			return err
		}
		return t.Rule.PostFilter(authed, principal, m.opt.Policy, out)
	}()
	if bad, ok := errors.AsType[*badArguments](err); ok {
		return nil, &badCall{message: "arguments of " + t.Name + ": " + bad.Error(), arguments: true}
	}
	if code := fault.CodeOf(refused); code == fault.CodeStepUp || code == fault.CodeUnauthenticated {
		return nil, refused
	}
	if err != nil {
		return toolError(rest.Message(err)), nil
	}
	body, err := rest.Marshal(redact.Agent(redact.Response(out)))
	if err != nil {
		return toolError("the result of " + t.Name + " cannot be written as JSON: " + err.Error()), nil
	}
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(body)}},
		"structuredContent": json.RawMessage(body),
	}, nil
}

func (m *Mux) refuse(w http.ResponseWriter, id json.RawMessage, err error) {
	if c := m.challenge(err); c != "" {
		w.Header().Set("WWW-Authenticate", c)
	}
	rest.SetRetryAfter(w.Header(), err)
	reply(w, rest.Status(err), response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: codeInvalidRequest, Message: rest.Message(err)}})
}

func reply(w http.ResponseWriter, status int, res response) {
	if res.ID == nil {
		res.ID = json.RawMessage("null")
	}
	body, err := json.Marshal(res)
	if err != nil {
		status = http.StatusInternalServerError
		body, _ = json.Marshal(response{JSONRPC: "2.0", ID: res.ID, Error: &rpcError{Code: codeInternal, Message: "the reply cannot be written as JSON: " + err.Error()}})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
