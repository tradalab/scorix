package mcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/tradalab/scorix/internal/mcpcore"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/transport/internal/gate"
)

func versions() []string { return slices.Concat([]string{mcpcore.ModernVersion}, ProtocolVersions) }

func (m *Mux) serveModern(w http.ResponseWriter, r *http.Request, req request, meta mcpcore.Meta, header http.Header) {
	res := response{JSONRPC: "2.0", ID: req.ID}
	if res.Error = checkHeaders(r.Header, req, meta); res.Error == nil {
		res.Error = meta.Check(versions())
	}
	if res.Error != nil {
		reply(w, http.StatusBadRequest, res)
		return
	}
	var result map[string]any
	switch req.Method {
	case "server/discover":
		result = mcpcore.Cacheable(mcpcore.Discovery(versions()), cacheFor)
	case "tools/list":
		if _, err := gate.Authenticate(r.Context(), m.opt.Auth, kernel.Call{Header: header}); err != nil {
			m.refuse(w, req.ID, err)
			return
		}
		result = mcpcore.Cacheable(map[string]any{"tools": m.descriptors()}, cacheFor)
	case "tools/call":
		out, err := m.call(r.Context(), header, req.Params)
		bad, malformed := errors.AsType[*badCall](err)
		switch {
		case malformed && bad.arguments:
			out = toolError(bad.message)
		case malformed:
			res.Error = &rpcError{Code: codeInvalidParams, Message: bad.message}
			reply(w, http.StatusOK, res)
			return
		case err != nil:
			m.refuse(w, req.ID, err)
			return
		}
		result = out
	default:
		res.Error = &rpcError{Code: codeMethodNotFound, Message: "unknown method: " + req.Method}
		reply(w, http.StatusNotFound, res)
		return
	}
	res.Result = mcpcore.Complete(result, m.opt.Name, m.opt.Version)
	reply(w, http.StatusOK, res)
}

func checkHeaders(h http.Header, req request, meta mcpcore.Meta) *rpcError {
	if meta.Modern() {
		if e := matches(h, "MCP-Protocol-Version", meta.Version, false); e != nil {
			return e
		}
	}
	if e := matches(h, "Mcp-Method", req.Method, false); e != nil {
		return e
	}
	if req.Method != "tools/call" {
		return nil
	}
	var p struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(req.Params, &p)
	return matches(h, "Mcp-Name", p.Name, true)
}

func matches(h http.Header, name, want string, encodable bool) *rpcError {
	mismatch := func(why string) *rpcError {
		return &rpcError{Code: mcpcore.CodeHeaderMismatch, Message: "Header mismatch: " + name + " " + why}
	}
	values := h.Values(name)
	if len(values) != 1 {
		return mismatch("must be sent exactly once")
	}
	got := strings.TrimSpace(values[0])
	if encoded, ok := strings.CutPrefix(got, "=?base64?"); ok && encodable {
		encoded, closed := strings.CutSuffix(encoded, "?=")
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || !closed {
			return mismatch("is not valid base64")
		}
		got = string(raw)
	}
	if got != want {
		return mismatch("does not match the request body")
	}
	return nil
}

func traced(h http.Header, meta mcpcore.Meta) http.Header {
	if meta.Traceparent == "" || h.Get("traceparent") != "" {
		return h
	}
	h = h.Clone()
	h.Set("traceparent", meta.Traceparent)
	if meta.Tracestate != "" {
		h.Set("tracestate", meta.Tracestate)
	}
	return h
}

func (m *Mux) allows(origin string) bool {
	if slices.Contains(m.opt.Origins, origin) {
		return true
	}
	if m.opt.Resource == nil {
		return false
	}
	u, err := url.Parse(m.opt.Resource.URL)
	return err == nil && origin == u.Scheme+"://"+u.Host
}
