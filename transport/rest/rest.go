// Package rest serves unary handlers as JSON REST routes, binding the path, query, headers
// and body of a request into one protobuf message the way the (scorix.v1.http) option says.
package rest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/slowbody"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/redact"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
	"github.com/tradalab/scorix/transport/internal/gate"
	"github.com/tradalab/scorix/validate"
	"github.com/tradalab/scorix/webreq"
)

// Options apply to every route of a Mux. Auth and Timeout are required.
type Options struct {
	Auth    kernel.Authenticator
	Timeout time.Duration
	// Policy answers for every route whose Rule names a permission.
	Policy kernel.Policy
	// WriteError answers a call that failed or was refused; nil writes
	// {"code": ..., "message": ...} with the HTTP status of the code, and "fields" naming each
	// broken rule of a request the contract refuses.
	WriteError func(w http.ResponseWriter, r *http.Request, err error)
	// Replay keeps outcomes for every route whose Rule sets Replay; share the Connect Mux's
	// store so a retry reaches the same outcome whichever transport it takes.
	Replay kernel.ReplayStore
	// Limiter counts the calls of every route whose Rule sets Rates; share the Connect Mux's so a
	// caller has one count whichever transport it takes.
	Limiter kernel.Limiter
	// InFlight counts the running calls of every route whose Rule sets Caps; nil counts this Mux's own.
	InFlight kernel.InFlight
	// Audit records every call to a route whose Rule sets Audit.
	Audit kernel.Auditor
	// Observer sees every call, audited or not; nil sees none.
	Observer kernel.Observer
	// MaxBody caps a request body in bytes, unless its Route sets its own; a larger one gets 413.
	// Zero means 4 MiB, below zero no cap.
	MaxBody int64
}

type Mux struct {
	opt        Options
	mux        *http.ServeMux
	background map[string]bool
}

func NewMux(opt Options) (*Mux, error) {
	switch {
	case opt.Auth == nil:
		return nil, errors.New("transport/rest: Options.Auth is required")
	case opt.Timeout <= 0:
		return nil, errors.New("transport/rest: Options.Timeout is required")
	}
	if opt.WriteError == nil {
		opt.WriteError = writeError
	}
	if opt.InFlight == nil {
		opt.InFlight = kernel.NewMemoryInFlight()
	}
	return &Mux{opt: opt, mux: http.NewServeMux(), background: map[string]bool{}}, nil
}

// Route is one REST binding, as generated from an rpc's (scorix.v1.http) option.
type Route struct {
	Method    string
	Path      string
	Procedure string
	// Body "*" decodes the request body into the message; empty decodes the query string.
	Body      string
	Anonymous bool
	// Headers maps a field name to the request header that fills it.
	Headers map[string]string
	Rule    kernel.Rule
	// MaxBody overrides Options.MaxBody for this route; zero keeps it.
	MaxBody int64
}

// Handle serves fn at r. It panics when the same method and path are handled twice, or when
// r.Rule needs a Policy, Audit, Replay store or Limiter the Mux lacks.
func Handle[Req, Res any, PReq interface {
	*Req
	proto.Message
}, PRes interface {
	*Res
	proto.Message
}](m *Mux, r Route, fn func(context.Context, *Req) (*Res, error)) {
	m.serve(r, func(hr *http.Request, r Route) (proto.Message, kernel.Fields, error) {
		req := PReq(new(Req))
		return req, kernel.ProtoFields(req), bind(req, r, hr)
	}, func(ctx context.Context, w http.ResponseWriter, hr *http.Request, msg proto.Message) (bool, error) {
		run := fn
		if key := hr.Header.Get("Idempotency-Key"); r.Rule.Replay && key != "" {
			run = func(ctx context.Context, in *Req) (*Res, error) {
				return scorixconnect.Replay(ctx, m.opt.Replay, r.Procedure, key, in, fn)
			}
		}
		res, err := run(ctx, (*Req)(msg.(PReq)))
		if err != nil {
			return false, err
		}
		p, _ := kernel.PrincipalFrom(ctx)
		if err := r.Rule.PostFilter(ctx, p, m.opt.Policy, PRes(res)); err != nil {
			return false, err
		}
		body, err := Marshal(redact.Response(PRes(res)))
		if err != nil {
			return false, err
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(body)
		return true, nil
	})
}

type (
	reader func(hr *http.Request, r Route) (proto.Message, kernel.Fields, error)
	runner func(ctx context.Context, w http.ResponseWriter, hr *http.Request, req proto.Message) (replied bool, err error)
)

func (m *Mux) serve(r Route, read reader, run runner) {
	if r.Rule.Permission != "" && m.opt.Policy == nil {
		panic("transport/rest: " + r.Method + " " + r.Path + " needs " + r.Rule.Permission + " and the Mux has no Policy")
	}
	if r.Rule.Audit && m.opt.Audit == nil {
		panic("transport/rest: " + r.Method + " " + r.Path + " is audited and the Mux has no Audit")
	}
	if r.Rule.Replay && m.opt.Replay == nil {
		panic("transport/rest: " + r.Method + " " + r.Path + " replays an Idempotency-Key and the Mux has no Replay store")
	}
	if len(r.Rule.Rates) > 0 && m.opt.Limiter == nil {
		panic("transport/rest: " + r.Method + " " + r.Path + " limits its rate and the Mux has no Limiter")
	}
	if r.MaxBody == 0 {
		r.MaxBody = m.opt.MaxBody
	}
	m.background[r.Method+" "+r.Path] = r.Rule.Background
	m.mux.HandleFunc(r.Method+" "+r.Path, func(w http.ResponseWriter, hr *http.Request) {
		var err error
		call := kernel.Call{Procedure: r.Procedure, Header: hr.Header, Anonymous: r.Anonymous || r.Rule.Anonymous}
		ctx, done := kernel.Observe(kernel.WithVia(hr.Context(), kernel.ViaREST), m.opt.Observer, "rest", call)
		defer scorixconnect.Settle(done, &err)
		start := time.Now()
		ctx, cancel := context.WithTimeout(ctx, r.Rule.TimeoutOr(m.opt.Timeout))
		defer cancel()
		by, _ := ctx.Deadline()
		hr, bodyDone := slowbody.Until(w, hr, by)
		defer bodyDone()
		var req proto.Message
		if r.Rule.Audit {
			defer scorixconnect.Settle(func(err error) {
				p, _ := kernel.PrincipalFrom(ctx)
				var clean proto.Message
				if req != nil {
					clean = redact.Log(req)
				}
				m.opt.Audit(ctx, kernel.Audit{Transport: "rest", Procedure: r.Procedure, Principal: p, Request: clean, Duration: time.Since(start), Err: err})
			}, &err)
		}
		replied := false
		err = func() error {
			ctx = kernel.WithAddress(ctx, webreq.Of(hr).ClientIP)
			if err := r.Rule.ThrottleAddress(ctx, m.opt.Limiter, r.Procedure); err != nil {
				return err
			}
			authed, err := gate.Authenticate(ctx, m.opt.Auth, call)
			if err != nil {
				return err
			}
			ctx = authed
			var fields kernel.Fields
			if req, fields, err = read(hr, r); err != nil {
				return unread(err)
			}
			ctx = kernel.WithRequest(ctx, fields)
			p, _ := kernel.PrincipalFrom(ctx)
			if err := r.Rule.ThrottleCaller(ctx, m.opt.Limiter, r.Procedure, p); err != nil {
				return err
			}
			if ctx, err = r.Rule.AdmitRequest(ctx, p, m.opt.Policy); err != nil {
				return err
			}
			if err := validate.Message(req); err != nil {
				return err
			}
			release, err := r.Rule.Hold(ctx, m.opt.InFlight, r.Procedure, p)
			if err != nil {
				return err
			}
			defer release()
			replied, err = run(ctx, w, hr, req)
			return err
		}()
		if err != nil && !replied {
			m.opt.WriteError(w, hr, err)
		}
	})
}

func unread(err error) error {
	code := connect.CodeInvalidArgument
	if _, big := errors.AsType[gate.TooLarge](err); big {
		code = connect.CodeResourceExhausted
	} else if errors.Is(err, slowbody.Err) {
		code = connect.CodeDeadlineExceeded
	}
	return connect.NewError(code, err)
}

// Background says r calls a route whose Rule is Background; server.Server asks before shedding.
func (m *Mux) Background(r *http.Request) bool {
	_, pattern := m.mux.Handler(r)
	return m.background[pattern]
}

func (m *Mux) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

func bind(msg proto.Message, r Route, hr *http.Request) error {
	if r.Body == "*" {
		raw, err := gate.ReadBody(hr, r.MaxBody)
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, msg); err != nil {
				return err
			}
		}
	}
	fields := msg.ProtoReflect().Descriptor().Fields()
	if r.Body == "" {
		query := hr.URL.Query()
		for key, values := range query {
			f := fields.ByJSONName(key)
			if f == nil {
				f = fields.ByName(protoreflect.Name(key))
				if f != nil && query.Has(f.JSONName()) {
					continue
				}
			}
			if f == nil || f.IsMap() {
				continue
			}
			if err := set(msg, f, values); err != nil {
				return err
			}
		}
	}
	for name, header := range r.Headers {
		f := fields.ByName(protoreflect.Name(name))
		msg.ProtoReflect().Clear(f)
		if v := hr.Header.Get(header); v != "" {
			if err := set(msg, f, []string{v}); err != nil {
				return err
			}
		}
	}
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if v := hr.PathValue(string(f.Name())); v != "" {
			if err := set(msg, f, []string{v}); err != nil {
				return err
			}
		}
	}
	return nil
}

func set(msg proto.Message, f protoreflect.FieldDescriptor, values []string) error {
	m := msg.ProtoReflect()
	if f.Cardinality() == protoreflect.Repeated {
		list := m.Mutable(f).List()
		for _, s := range values {
			v, err := scalar(f, s)
			if err != nil {
				return err
			}
			list.Append(v)
		}
		return nil
	}
	v, err := scalar(f, values[0])
	if err != nil {
		return err
	}
	m.Set(f, v)
	return nil
}

func scalar(f protoreflect.FieldDescriptor, s string) (protoreflect.Value, error) {
	bad := func() (protoreflect.Value, error) {
		return protoreflect.Value{}, fmt.Errorf("%s: %q is not a %s", f.JSONName(), s, f.Kind())
	}
	switch f.Kind() {
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(s), nil
	case protoreflect.BoolKind:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfBool(b), nil
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		n, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfInt32(int32(n)), nil
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfInt64(n), nil
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfUint32(uint32(n)), nil
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfUint64(n), nil
	case protoreflect.FloatKind:
		n, err := strconv.ParseFloat(s, 32)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfFloat32(float32(n)), nil
	case protoreflect.DoubleKind:
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfFloat64(n), nil
	case protoreflect.BytesKind:
		s = strings.TrimRight(strings.ReplaceAll(s, " ", "+"), "=")
		enc := base64.RawStdEncoding
		if strings.ContainsAny(s, "-_") {
			enc = base64.RawURLEncoding
		}
		b, err := enc.DecodeString(s)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfBytes(b), nil
	case protoreflect.EnumKind:
		if v := f.Enum().Values().ByName(protoreflect.Name(s)); v != nil {
			return protoreflect.ValueOfEnum(v.Number()), nil
		}
		n, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return bad()
		}
		return protoreflect.ValueOfEnum(protoreflect.EnumNumber(n)), nil
	}
	return protoreflect.Value{}, fmt.Errorf("%s: a %s is not read from a path, query or header", f.JSONName(), f.Kind())
}

var statusOf = map[connect.Code]int{
	connect.CodeCanceled:           499,
	connect.CodeUnknown:            http.StatusInternalServerError,
	connect.CodeInvalidArgument:    http.StatusBadRequest,
	connect.CodeDeadlineExceeded:   http.StatusGatewayTimeout,
	connect.CodeNotFound:           http.StatusNotFound,
	connect.CodeAlreadyExists:      http.StatusConflict,
	connect.CodePermissionDenied:   http.StatusForbidden,
	connect.CodeResourceExhausted:  http.StatusTooManyRequests,
	connect.CodeFailedPrecondition: http.StatusBadRequest,
	connect.CodeAborted:            http.StatusConflict,
	connect.CodeOutOfRange:         http.StatusBadRequest,
	connect.CodeUnimplemented:      http.StatusNotImplemented,
	connect.CodeInternal:           http.StatusInternalServerError,
	connect.CodeUnavailable:        http.StatusServiceUnavailable,
	connect.CodeDataLoss:           http.StatusInternalServerError,
	connect.CodeUnauthenticated:    http.StatusUnauthorized,
}

// Status is the HTTP status a call failing with err answers: the one err names through an
// HTTPStatus() int method, else the one its code maps to.
func Status(err error) int {
	if s, ok := errors.AsType[interface {
		error
		HTTPStatus() int
	}](err); ok {
		return s.HTTPStatus()
	}
	return statusOf[scorixconnect.Code(err)]
}

// Message is err's text without the code prefix a *connect.Error prints.
func Message(err error) string { return gate.Message(err) }

func writeError(w http.ResponseWriter, _ *http.Request, err error) {
	out := map[string]any{"code": scorixconnect.Code(err).String(), "message": Message(err)}
	if broken := scorixconnect.Violations(err); len(broken) > 0 {
		out["fields"] = broken
	}
	body, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if c := Challenge(err); c != "" {
		w.Header().Set("WWW-Authenticate", c)
	}
	SetRetryAfter(w.Header(), err)
	w.WriteHeader(Status(err))
	_, _ = w.Write(body)
}

// SetRetryAfter sets Retry-After when err is the refusal of a rate, for an Options.WriteError.
func SetRetryAfter(h http.Header, err error) {
	if after, ok := kernel.RetryAfter(err); ok {
		h.Set("Retry-After", strconv.FormatInt(after, 10))
	}
}

// Challenge is the WWW-Authenticate value err asks for: the RFC 9470 step-up challenge for
// fault.CodeStepUp with acr_values and max_age only when the refusal names them, a bare
// Bearer challenge for any other 401, else "".
func Challenge(err error) string {
	fe, ok := errors.AsType[*fault.Error](err)
	if !ok {
		if err != nil && Status(err) == http.StatusUnauthorized {
			return "Bearer"
		}
		return ""
	}
	switch fe.Code {
	case fault.CodeStepUp:
		c := `Bearer error="insufficient_user_authentication"`
		if acr, _ := fe.Details["acr"].(string); acr != "" {
			c += `, acr_values=` + strconv.Quote(acr)
		}
		if age, ok := fe.Details["max_age"].(int64); ok {
			c += `, max_age=` + strconv.FormatInt(age, 10)
		}
		return c
	case fault.CodeUnauthenticated:
		return "Bearer"
	}
	return ""
}
