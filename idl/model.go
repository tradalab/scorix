package idl

import (
	"time"

	"github.com/tradalab/scorix/validate"
)

// File is one app.proto read into the model every generator works from.
type File struct {
	// Package is the last segment of the proto package; ProtoPackage is all of it.
	Package       string
	ProtoPackage  string
	HasEmpty      bool
	HasMiddleware bool
	Middlewares   []string
	Messages      []Message
	Services      []Service
	// Natives is empty after Parse; a generator that splits out the @native services puts them
	// here, leaving those marked `@native expose` in Services too.
	Natives []Service
	// Roles are the file's (scorix.v1.roles) roles in declaration order; Superuser names the one
	// that passes every check, empty for none.
	Roles     []Role
	Superuser string
}

// Role is one role of (scorix.v1.roles): the permissions it grants, in declaration order.
type Role struct {
	Name        string
	Permissions []string
	Description string
}

type Message struct {
	Name   string
	GoName string
	Fields []Field
}

type Field struct {
	Name     string
	JSONName string
	GoName   string
	Type     string
	GoType   string
	TSType   string
	Repeated bool
	// Optional is set by the proto3 optional keyword: the field has presence, so it is a pointer
	// in Go, nullable in TS, and null on REST while unset.
	Optional bool
	// Map is a map<MapKey, Type> field, an object on REST.
	Map    bool
	MapKey string
	// Enum names the values of an enum field (or map value) in declaration order.
	Enum []string
	// WireName is the field's protobuf JSON name, the one a network caller sends.
	WireName string
	// Header is the request header a REST route fills this field from.
	Header string
	// Class is "pii", "secret" or empty, from the field's (scorix.v1.field) option.
	Class string
	// WriteOnly is a field a caller sends and no response carries, (scorix.v1.field) write_only.
	WriteOnly bool
	// Rules are what a request must keep, from the field's (scorix.v1.field) option.
	Rules validate.Rules
}

// MustBeSent reports whether a request that leaves the field out is refused: it is required, or a
// plain number, which then reads as 0, whose bounds leave 0 out.
func (f Field) MustBeSent() bool {
	low, high := f.Rules.Min, f.Rules.Max
	return f.Rules.Required || !f.Optional && !f.Repeated && (low != nil && *low > 0 || high != nil && *high < 0)
}

// HTTP is an rpc's REST route, from its (scorix.v1.http) option.
type HTTP struct {
	Method string
	Path   string
	// Body is "*" when the request body is the message, empty when the query is.
	Body      string
	Anonymous bool
	// Params are the {name} segments of Path, in order.
	Params []string
}

type Service struct {
	Name        string
	Package     string
	Middlewares []string
	// Parse keeps every rpc in RPCs, events flagged IsEvent; Events is for a caller that splits them out.
	RPCs         []RPC
	Events       []RPC
	Native       bool
	NativeExpose bool
}

type RPC struct {
	Name          string
	LogicName     string
	MethodName    string
	FileName      string
	CommandName   string
	Middlewares   []string
	RequestType   string
	ResponseType  string
	RequestGoType string
	ResultGoType  string
	RequestTSType string
	ResultTSType  string

	// Arity is "unary", "server-stream", "client-stream" or "bidi".
	Arity          string
	IsServerStream bool

	IsEvent     bool
	EventDir    string
	EventName   string
	EventGoName string

	MCP             bool
	MCPDestructive  bool
	MCPToolName     string
	MCPSchema       string
	MCPOutputSchema string
	// MCPTimeout is zero when the rpc keeps mcpcore's default.
	MCPTimeout time.Duration

	CLI            bool
	CLIDestructive bool
	CLIHeadless    bool
	CLIExec        bool
	CLITimeout     time.Duration
	CLIArg         string
	CLIRest        string
	CLISecret      string
	CLISchema      string
	// Doc is the rpc's leading comment without its annotation lines.
	Doc string

	NativeMethod string

	// HTTP is nil for an rpc that has no REST route.
	HTTP *HTTP

	// Effect is "readonly", "idempotent", "mutating", "destructive", or empty when neither
	// the (scorix.v1.rpc) option nor the rpc's name says.
	Effect     string
	Timeout    time.Duration
	Permission string
	// Replay is true when a retry carrying an Idempotency-Key gets the first outcome.
	Replay bool
	// Audit is true when every call is recorded: unless READONLY, or as (scorix.v1.rpc) audit says.
	Audit bool
	// Acr is the sign-in strength a caller needs; empty takes any.
	Acr string
	// Agent is "allow", "confirm", "deny", or empty when an agent gets the default for Effect.
	Agent string
	// Anonymous is true when the rpc takes a caller with no sign-in, from (scorix.v1.rpc) or (scorix.v1.http).
	Anonymous bool
	// MaxAge is how old a sign-in may be; zero takes any.
	MaxAge time.Duration
	// Resource is the resource permission is checked on, nil when the rpc names none.
	Resource *ResourceRef
	// ResourceList is the resource type a listing narrows to the caller's filter.
	ResourceList string
	// ListKey is the element field a listing's ids are read from, from resource_list
	// "type:{field}"; empty reads id.
	ListKey string
	// HideDenied answers a refusal on Resource as not found.
	HideDenied bool
	// FilterInHandler is true when the handler applies the ResourceList filter and no check
	// runs after the read.
	FilterInHandler bool
	// Rates bound how often the rpc is called.
	Rates []Rate
	// Caps bound how many calls of the rpc run at once.
	Caps []Cap
	// Background marks work nobody is waiting for, refused first when the service sheds load.
	Background bool

	// List is nil for an rpc that does not page.
	List *List

	// Legacy names the comment annotations, such as "@mcp", the rpc still uses in place of a trait.
	Legacy []string
}

// ResourceRef is (scorix.v1.rpc) resource "type:{field}" read apart.
type ResourceRef struct {
	Type  string
	Field string
}

// Rate is one (scorix.v1.rpc) rate; Per is "caller", "tenant", "address" or "all".
type Rate struct {
	Calls  int
	Window time.Duration
	Per    string
}

// Cap is one (scorix.v1.rpc) in_flight; Per is as in Rate.
type Cap struct {
	Calls int
	Per   string
}

// List is an rpc's (scorix.v1.list) option.
type List struct {
	Default int32
	Max     int32
	Order   []Order
	// Total is true when the request has want_total and the response total_size.
	Total bool
}

type Order struct {
	Column string
	Desc   bool
}
