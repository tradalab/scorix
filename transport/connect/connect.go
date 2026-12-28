// Package connect serves handlers over Connect, gRPC and gRPC-Web from one route,
// so a browser, a Connect client and an existing gRPC client reach the same handler.
package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/idl/scorixpb"
	"github.com/tradalab/scorix/internal/slowbody"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/redact"
	"github.com/tradalab/scorix/transport/internal/gate"
	"github.com/tradalab/scorix/validate"
	"github.com/tradalab/scorix/webreq"
)

// Options apply to every handler of a Mux. Auth and Timeout are required; NewMux fails without them.
type Options struct {
	Auth kernel.Authenticator
	// Timeout bounds each call a Rule sets no timeout for; a shorter caller deadline wins.
	Timeout time.Duration
	// Policy answers for every procedure whose Rule names a permission.
	Policy kernel.Policy
	// Wire turns errors that are neither a *connect.Error nor a *fault.Error into what the
	// caller receives; nil, or a code of 0, leaves the error as connect's CodeUnknown.
	Wire func(error) *connect.Error
	// Replay keeps outcomes for every procedure whose Rule sets Replay.
	Replay kernel.ReplayStore
	// Limiter counts the calls of every procedure whose Rule sets Rates.
	Limiter kernel.Limiter
	// InFlight counts the running calls of every procedure whose Rule sets Caps; nil counts this
	// Mux's own.
	InFlight kernel.InFlight
	// Audit records every call to a procedure whose Rule sets Audit.
	Audit kernel.Auditor
	// Observer sees every call, audited or not; nil sees none.
	Observer kernel.Observer
	// ReadMaxBytes caps each request message; a larger one fails with CodeResourceExhausted.
	// Zero means the 4 MiB cap the REST and MCP transports use.
	ReadMaxBytes int
}

type Mux struct {
	opt        Options
	routes     map[string]http.Handler
	kinds      map[string]connect.StreamType
	background map[string]bool
	bodyBy     map[string]time.Duration
}

func NewMux(opt Options) (*Mux, error) {
	switch {
	case opt.Auth == nil:
		return nil, errors.New("transport/connect: Options.Auth is required")
	case opt.Timeout <= 0:
		return nil, errors.New("transport/connect: Options.Timeout is required")
	}
	if opt.ReadMaxBytes == 0 {
		opt.ReadMaxBytes = gate.MaxBody
	}
	if opt.InFlight == nil {
		opt.InFlight = kernel.NewMemoryInFlight()
	}
	return &Mux{opt: opt, routes: map[string]http.Handler{}, kinds: map[string]connect.StreamType{}, background: map[string]bool{}, bodyBy: map[string]time.Duration{}}, nil
}

// Unary registers fn under procedure ("/pkg.Service/Method") with its contract rule. It panics
// when procedure is registered twice, or rule needs a Policy, Audit, Replay store or Limiter the Mux lacks.
func Unary[Req, Res any](m *Mux, procedure string, rule kernel.Rule, fn func(context.Context, *Req) (*Res, error)) {
	m.claim(procedure, rule, connect.StreamTypeUnary)
	m.routes[procedure] = connect.NewUnaryHandler(procedure, func(ctx context.Context, req *connect.Request[Req]) (*connect.Response[Res], error) {
		var out *Res
		err := m.serve(ctx, procedure, rule, req.Header(), req.Msg, func(ctx context.Context) (err error) {
			key := req.Header().Get("Idempotency-Key")
			if !rule.Replay || key == "" {
				out, err = fn(ctx, req.Msg)
			} else {
				out, err = Replay(ctx, m.opt.Replay, procedure, key, req.Msg, func(ctx context.Context, in *Req) (*Res, error) {
					res, err := fn(ctx, in)
					if err != nil {
						return nil, m.wire(err)
					}
					return res, nil
				})
			}
			if err != nil {
				return err
			}
			return m.postFilter(ctx, rule, out)
		})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(writeOnlyCleared(out)), nil
	}, m.limit())
}

// ServerStream registers fn, which answers one request with any number of messages through
// send, under the same gates and rule as Unary. The rule's timeout bounds the whole stream;
// send fails once the caller has gone, and fn's error ends the stream with its code.
func ServerStream[Req, Res any](m *Mux, procedure string, rule kernel.Rule, fn func(ctx context.Context, req *Req, send func(*Res) error) error) {
	m.claim(procedure, rule, connect.StreamTypeServer)
	m.routes[procedure] = connect.NewServerStreamHandler(procedure, func(ctx context.Context, req *connect.Request[Req], st *connect.ServerStream[Res]) error {
		return m.serve(ctx, procedure, rule, req.Header(), req.Msg, func(ctx context.Context) error {
			return fn(ctx, req.Msg, func(res *Res) error {
				if err := m.postFilter(ctx, rule, res); err != nil {
					return err
				}
				return st.Send(writeOnlyCleared(res))
			})
		})
	}, m.limit())
}

// ClientStream registers fn, which reads any number of messages through recv and answers once,
// under the same gates and rule as Unary. recv returns io.EOF after the caller's last message.
func ClientStream[Req, Res any](m *Mux, procedure string, rule kernel.Rule, fn func(ctx context.Context, recv func() (*Req, error)) (*Res, error)) {
	m.claim(procedure, rule, connect.StreamTypeClient)
	m.routes[procedure] = connect.NewClientStreamHandler(procedure, func(ctx context.Context, st *connect.ClientStream[Req]) (*connect.Response[Res], error) {
		var out *Res
		err := m.serve(ctx, procedure, rule, st.RequestHeader(), nil, func(ctx context.Context) (err error) {
			out, err = fn(ctx, func() (*Req, error) {
				if st.Receive() {
					return checked(st.Msg(), nil)
				}
				if err := st.Err(); err != nil {
					return nil, err
				}
				return nil, io.EOF
			})
			if err != nil {
				return err
			}
			return m.postFilter(ctx, rule, out)
		})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(writeOnlyCleared(out)), nil
	}, m.limit())
}

// BidiStream registers fn, which reads through recv and writes through send in any order, under
// the same gates and rule as Unary. It needs HTTP/2 end to end; recv returns io.EOF after the
// caller's last message, and neither may be used once fn has returned.
func BidiStream[Req, Res any](m *Mux, procedure string, rule kernel.Rule, fn func(ctx context.Context, recv func() (*Req, error), send func(*Res) error) error) {
	m.claim(procedure, rule, connect.StreamTypeBidi)
	m.routes[procedure] = connect.NewBidiStreamHandler(procedure, func(ctx context.Context, st *connect.BidiStream[Req, Res]) error {
		return m.serve(ctx, procedure, rule, st.RequestHeader(), nil, func(ctx context.Context) error {
			return fn(ctx, func() (*Req, error) { return checked(st.Receive()) }, func(res *Res) error {
				if err := m.postFilter(ctx, rule, res); err != nil {
					return err
				}
				return st.Send(writeOnlyCleared(res))
			})
		})
	}, m.limit())
}

func (m *Mux) serve(ctx context.Context, procedure string, rule kernel.Rule, h http.Header, req any, run func(context.Context) error) (err error) {
	ctx, done := kernel.Observe(kernel.WithVia(ctx, kernel.ViaConnect), m.opt.Observer, "connect", kernel.Call{Procedure: procedure, Header: h, Anonymous: rule.Anonymous})
	defer Settle(done, &err)
	start := time.Now()
	authed, cancel, err := m.enter(ctx, procedure, rule, h, req)
	defer cancel()
	if rule.Audit {
		defer Settle(func(err error) { m.audit(authed, ctx, procedure, start, req, err) }, &err)
	}
	if err != nil {
		return m.wire(err)
	}
	if err := run(authed); err != nil {
		return m.wire(err)
	}
	return nil
}

// Settle, deferred as Settle(done, &err), hands done the call's error, or a CodeInternal error
// when the call panics, and then lets the panic go on.
func Settle(done func(error), err *error) {
	if p := recover(); p != nil {
		done(connect.NewError(connect.CodeInternal, fmt.Errorf("the handler panicked: %v", p)))
		panic(p)
	}
	done(*err)
}

func (m *Mux) limit() connect.HandlerOption { return connect.WithReadMaxBytes(m.opt.ReadMaxBytes) }

func (m *Mux) claim(procedure string, rule kernel.Rule, kind connect.StreamType) {
	if _, dup := m.routes[procedure]; dup {
		panic("transport/connect: " + procedure + " registered twice")
	}
	if rule.Permission != "" && m.opt.Policy == nil {
		panic("transport/connect: " + procedure + " needs " + rule.Permission + " and the Mux has no Policy")
	}
	if rule.Audit && m.opt.Audit == nil {
		panic("transport/connect: " + procedure + " is audited and the Mux has no Audit")
	}
	if rule.Replay && m.opt.Replay == nil {
		panic("transport/connect: " + procedure + " replays an Idempotency-Key and the Mux has no Replay store")
	}
	if len(rule.Rates) > 0 && m.opt.Limiter == nil {
		panic("transport/connect: " + procedure + " limits its rate and the Mux has no Limiter")
	}
	m.kinds[procedure], m.background[procedure] = kind, rule.Background
	if kind == connect.StreamTypeUnary || kind == connect.StreamTypeServer {
		m.bodyBy[procedure] = rule.TimeoutOr(m.opt.Timeout)
	}
}

func (m *Mux) audit(authed, ctx context.Context, procedure string, start time.Time, req any, err error) {
	if authed == nil {
		authed = ctx
	}
	p, _ := kernel.PrincipalFrom(authed)
	var clean proto.Message
	if msg, ok := req.(proto.Message); ok {
		clean = redact.Log(msg)
	}
	m.opt.Audit(authed, kernel.Audit{Transport: "connect", Procedure: procedure, Principal: p, Request: clean, Duration: time.Since(start), Err: err})
}

func (m *Mux) enter(ctx context.Context, procedure string, rule kernel.Rule, h http.Header, req any) (context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, rule.TimeoutOr(m.opt.Timeout))
	if err := rule.ThrottleAddress(ctx, m.opt.Limiter, procedure); err != nil {
		return nil, cancel, err
	}
	ctx, err := gate.Authenticate(ctx, m.opt.Auth, kernel.Call{Procedure: procedure, Header: h, Anonymous: rule.Anonymous})
	if err != nil {
		return nil, cancel, err
	}
	if msg, ok := req.(proto.Message); ok {
		ctx = kernel.WithRequest(ctx, kernel.ProtoFields(msg))
	}
	p, _ := kernel.PrincipalFrom(ctx)
	if err := rule.ThrottleCaller(ctx, m.opt.Limiter, procedure, p); err != nil {
		return ctx, cancel, err
	}
	if ctx, err = rule.AdmitRequest(ctx, p, m.opt.Policy); err != nil {
		return ctx, cancel, err
	}
	if msg, ok := req.(proto.Message); ok {
		if err := validate.Message(msg); err != nil {
			return ctx, cancel, err
		}
	}
	release, err := rule.Hold(ctx, m.opt.InFlight, procedure, p)
	if err != nil {
		return ctx, cancel, err
	}
	return ctx, func() { release(); cancel() }, nil
}

func checked[Req any](req *Req, err error) (*Req, error) {
	if err != nil {
		return nil, err
	}
	if msg, ok := any(req).(proto.Message); ok {
		if err := validate.Message(msg); err != nil {
			return nil, err
		}
	}
	return req, nil
}

func (m *Mux) postFilter(ctx context.Context, rule kernel.Rule, res any) error {
	p, _ := kernel.PrincipalFrom(ctx)
	return rule.PostFilter(ctx, p, m.opt.Policy, res)
}

func writeOnlyCleared[T any](res *T) *T {
	msg, ok := any(res).(proto.Message)
	if !ok {
		return res
	}
	out, _ := any(redact.Response(msg)).(*T)
	return out
}

var faultCodes = map[string]connect.Code{
	fault.CodeInternal:           connect.CodeInternal,
	fault.CodeNotFound:           connect.CodeNotFound,
	fault.CodeDenied:             connect.CodePermissionDenied,
	fault.CodeCanceled:           connect.CodeCanceled,
	fault.CodeOverloaded:         connect.CodeResourceExhausted,
	fault.CodeUnavailable:        connect.CodeUnavailable,
	fault.CodeInvalid:            connect.CodeInvalidArgument,
	fault.CodeUnauthenticated:    connect.CodeUnauthenticated,
	fault.CodeStepUp:             connect.CodeUnauthenticated,
	fault.CodeConfirm:            connect.CodeFailedPrecondition,
	fault.CodeFailedPrecondition: connect.CodeFailedPrecondition,
}

// Code is the code err reaches a caller with: a *connect.Error keeps its own, a *fault.Error
// maps onto the closest, a context error keeps its meaning, and anything else is CodeUnknown.
func Code(err error) connect.Code {
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		return ce.Code()
	}
	if code, ok := faultCodes[fault.CodeOf(err)]; ok {
		return code
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return connect.CodeDeadlineExceeded
	case errors.Is(err, context.Canceled):
		return connect.CodeCanceled
	}
	return connect.CodeUnknown
}

// Violations are the broken field rules err names, whether this process refused the request or a
// service it called did; nil for any other error.
func Violations(err error) []validate.Violation {
	if out := validate.Violations(err); out != nil {
		return out
	}
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return nil
	}
	var out []validate.Violation
	for _, d := range ce.Details() {
		msg, err := d.Value()
		if err != nil {
			continue
		}
		if in, ok := msg.(*scorixpb.InvalidRequest); ok {
			for _, v := range in.GetViolations() {
				out = append(out, validate.Violation{Field: v.GetField(), Rule: v.GetRule(), Message: v.GetMessage()})
			}
		}
	}
	return out
}

func (m *Mux) wire(err error) error {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if code, ok := faultCodes[fault.CodeOf(err)]; ok {
		ce := connect.NewError(code, err)
		if after, ok := kernel.RetryAfter(err); ok {
			ce.Meta().Set("Retry-After", strconv.FormatInt(after, 10))
		}
		if broken := validate.Violations(err); len(broken) > 0 {
			out := &scorixpb.InvalidRequest{}
			for _, v := range broken {
				out.Violations = append(out.Violations, &scorixpb.InvalidRequest_Violation{Field: v.Field, Rule: v.Rule, Message: v.Message})
			}
			if d, err := connect.NewErrorDetail(out); err == nil {
				ce.AddDetail(d)
			}
		}
		return ce
	}
	if m.opt.Wire != nil {
		if ce := m.opt.Wire(err); ce != nil && ce.Code() != 0 {
			return ce
		}
	}
	return err
}

// Kind is how procedure streams; false when nothing is registered under it.
func (m *Mux) Kind(procedure string) (connect.StreamType, bool) {
	kind, ok := m.kinds[procedure]
	return kind, ok
}

// ReadLimit is the cap on one request message, Options.ReadMaxBytes or its default; below zero there is none.
func (m *Mux) ReadLimit() int { return m.opt.ReadMaxBytes }

// Background says r calls a procedure whose Rule is Background; server.Server asks before shedding.
func (m *Mux) Background(r *http.Request) bool { return m.background[r.URL.Path] }

func (m *Mux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h, ok := m.routes[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if d, whole := m.bodyBy[r.URL.Path]; whole {
		var done func()
		r, done = slowbody.Until(w, r, time.Now().Add(d))
		defer done()
	}
	h.ServeHTTP(w, r.WithContext(kernel.WithAddress(r.Context(), webreq.Of(r).ClientIP)))
}
