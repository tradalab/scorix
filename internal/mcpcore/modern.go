package mcpcore

import (
	"encoding/json"
	"slices"
	"time"
)

// ModernVersion is the revision that carries version, client and capabilities on every request;
// the older ones in ProtocolVersions agree on them once through initialize.
const ModernVersion = "2026-07-28"

const (
	CodeHeaderMismatch     = -32020
	CodeUnsupportedVersion = -32022
)

const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaClient       = "io.modelcontextprotocol/clientInfo"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServer       = "io.modelcontextprotocol/serverInfo"
)

// Meta is what one request says about itself; a request of an older revision has no Version.
type Meta struct {
	Version     string
	Client      string
	Traceparent string
	Tracestate  string

	capable bool
}

func (m Meta) Modern() bool { return m.Version != "" }

func MetaOf(params json.RawMessage) Meta {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(params, &p) != nil {
		return Meta{}
	}
	text := func(key string) (s string) {
		_ = json.Unmarshal(p.Meta[key], &s)
		return s
	}
	m := Meta{Version: text(metaVersion), Traceparent: text("traceparent"), Tracestate: text("tracestate")}
	var client struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(p.Meta[metaClient], &client)
	m.Client = client.Name
	var caps map[string]json.RawMessage
	m.capable = json.Unmarshal(p.Meta[metaCapabilities], &caps) == nil && caps != nil
	return m
}

// Check refuses a modern request a server speaking versions cannot answer as asked.
func (m Meta) Check(versions []string) *RPCError {
	switch {
	case m.Version == "":
		return &RPCError{Code: CodeInvalidParams, Message: "the request's _meta names no " + metaVersion}
	case m.Version != ModernVersion:
		return &RPCError{Code: CodeUnsupportedVersion, Message: "Unsupported protocol version", Data: map[string]any{"supported": versions, "requested": m.Version}}
	case !m.capable:
		return &RPCError{Code: CodeInvalidParams, Message: "the request's _meta needs an object " + metaCapabilities}
	}
	return nil
}

func versions() []string { return slices.Concat([]string{ModernVersion}, ProtocolVersions) }

// Complete marks result as a finished answer of the modern revision, naming the server.
func Complete(result map[string]any, name, version string) map[string]any {
	result["resultType"] = "complete"
	result["_meta"] = map[string]any{metaServer: map[string]any{"name": name, "version": version}}
	return result
}

// Cacheable tells the client how long a list stays good, and that no other caller may be handed it.
func Cacheable(result map[string]any, ttl time.Duration) map[string]any {
	result["ttlMs"] = ttl.Milliseconds()
	result["cacheScope"] = "private"
	return result
}

// Discovery answers server/discover, offering versions.
func Discovery(versions []string) map[string]any {
	return map[string]any{"supportedVersions": versions, "capabilities": map[string]any{"tools": map[string]any{}}}
}
