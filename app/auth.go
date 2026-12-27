package app

import (
	"context"
	"encoding/json"
	"os/user"
	"reflect"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tradalab/scorix/fault"
	pb "github.com/tradalab/scorix/idl/scorixpb"
	"github.com/tradalab/scorix/internal/atdevice"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/redact"
	"github.com/tradalab/scorix/validate"
)

var localName = sync.OnceValue(func() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return "local:" + u.Username
	}
	return "local"
})

// LocalPrincipal is the person signed in to this machine, the caller of every window and of
// the command line.
func LocalPrincipal() kernel.Principal {
	return kernel.Principal{Kind: kernel.User, ID: localName()}
}

func caller(ctx context.Context, via kernel.Via, p kernel.Principal) context.Context {
	ctx = kernel.WithVia(kernel.WithPrincipal(atdevice.Clear(ctx), p), via)
	if p == LocalPrincipal() && (via == kernel.ViaIPC || via == kernel.ViaCLI) {
		ctx = atdevice.Mark(ctx, string(p.Kind), p.ID)
	}
	return ctx
}

// RequestType names the Go type command name decodes its request into, so an audited call
// records the request redacted by that type's scorix struct tags; codegen calls it.
func (a *App) RequestType(name string, req any) {
	t := reflect.TypeOf(req)
	a.mu.Lock()
	a.noteAuthName(func(n *authNames) *[]string { return &n.types }, name)
	if a.reqTypes == nil {
		a.reqTypes = map[string]reflect.Type{}
	}
	a.reqTypes[name] = t
	a.mu.Unlock()
}

func (a *App) auditBody(name string, data json.RawMessage) json.RawMessage {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	a.mu.Lock()
	t, typed := a.reqTypes[name]
	a.mu.Unlock()
	if typed {
		if body, isProto := protoAuditBody(t, data); isProto {
			return body
		}
		return redact.LogJSON(t, data)
	}
	return redactArgs(data)
}

func (a *App) checkRequest(name string, data json.RawMessage) error {
	a.mu.Lock()
	t := a.reqTypes[name]
	a.mu.Unlock()
	if t == nil || t.Kind() != reflect.Pointer || !validate.Has(t) {
		return nil
	}
	req := reflect.New(t.Elem()).Interface()
	msg, isProto := req.(proto.Message)
	if len(data) > 0 && string(data) != "null" {
		var err error
		if isProto {
			err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(data, msg)
		} else {
			err = json.Unmarshal(data, req)
		}
		if err != nil {
			return fault.Errorf(fault.CodeInvalid, "the request of %s: %v", name, err)
		}
	}
	if isProto {
		return validate.Message(msg)
	}
	return validate.Struct(req)
}

func protoAuditBody(t reflect.Type, data json.RawMessage) (json.RawMessage, bool) {
	if t.Kind() != reflect.Pointer {
		return nil, false
	}
	msg, ok := reflect.New(t.Elem()).Interface().(proto.Message)
	if !ok {
		return nil, false
	}
	if protojson.Unmarshal(data, msg) != nil {
		return nil, true
	}
	b, err := protojson.Marshal(redact.Log(msg))
	if err != nil {
		return nil, true
	}
	return b, true
}

// Rule sets what the contract says about the command, rpc or inbound event name; codegen calls it
// for each. With no Rule an app name answers only the person at this device once an Authorizer
// decides; with none deciding it is let through as kernel.Rule{} lets it.
func (a *App) Rule(name string, rule kernel.Rule) {
	a.mu.Lock()
	a.noteAuthName(func(n *authNames) *[]string { return &n.rules }, name)
	if a.rules == nil {
		a.rules = map[string]kernel.Rule{}
	}
	a.rules[name] = rule
	a.mu.Unlock()
}

func (a *App) ruleOf(name string) kernel.Rule {
	a.mu.Lock()
	defer a.mu.Unlock()
	rule := a.rules[name]
	if rule.Agent != kernel.AgentDefault {
		return rule
	}
	for _, t := range a.mcpTools {
		if t.Command != name {
			continue
		}
		rule.Agent = kernel.AgentAllow
		if t.Destructive {
			rule.Agent = kernel.AgentConfirm
		}
	}
	return rule
}

var allowAll = kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return nil })

func (a *App) gate(ctx context.Context, name string, data json.RawMessage, run func(context.Context) error) error {
	p, ok := kernel.PrincipalFrom(ctx)
	if !ok {
		if kernel.ViaFrom(ctx) == kernel.ViaInternal {
			return run(ctx)
		}
		return errNoPrincipal(name)
	}
	ctx = ownCall(ctx, data)
	rule := a.ruleOf(name)
	pol := a.policy()
	start := time.Now()
	ctx = kernel.Enter(ctx, name, p)
	ctx, err := a.admitLocal(ctx, name)
	if err == nil {
		err = admitDevice(ctx, name)
	}
	if err == nil {
		err = a.refuseUnruled(ctx, name, p)
	}
	if err == nil {
		err = rule.ThrottleAddress(ctx, a.limiter, name)
	}
	if err == nil {
		err = rule.ThrottleCaller(ctx, a.limiter, name, p)
	}
	if err == nil {
		ctx, err = rule.AdmitRequest(ctx, p, pol)
		err = a.stepUpHint(ctx, err)
	}
	if err == nil {
		err = a.checkRequest(name, data)
	}
	if err == nil {
		var release func()
		if release, err = rule.Hold(ctx, a.running, name, p); err == nil {
			defer release()
		}
	}
	if err == nil {
		if f, planned := kernel.FilterFrom(ctx); planned && f.Kind == kernel.FilterCheck && rule.ResourceList != "" && !rule.FilterInHandler {
			admitted := ctx
			ctx = withPostFilter(ctx, func(res any) error { return rule.PostFilter(admitted, p, pol, res) })
		}
		if rule.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, rule.Timeout)
			defer cancel()
		}
		err = a.stepUpHint(ctx, run(ctx))
	}
	res := resourceOf(ctx, rule)
	if au, ok := a.auth.(AuthAudit); ok && fault.CodeOf(err) == fault.CodeDenied {
		au.Denied(ctx, p, name, rule.Permission, res)
	}
	if rule.Audit {
		a.audit(ctx, kernel.Audit{Transport: string(kernel.ViaFrom(ctx)), Procedure: name, Principal: p, Body: a.auditBody(name, data), Duration: time.Since(start), Err: err, Resource: res})
	}
	return err
}

func ownCall(ctx context.Context, data json.RawMessage) context.Context {
	var fields kernel.Fields
	if data != nil {
		fields = kernel.JSONFields(data)
	}
	ctx = context.WithValue(kernel.WithRequest(ctx, fields), auditDataKey{}, data)
	return context.WithValue(ctx, postFilterKey{}, nil)
}

var deviceCommands = map[string]bool{
	"sys:auth:lock": true, "sys:auth:unlock": true, "sys:auth:stepUp": true, "sys:launch": true,
	"sys:mcp:status": true, "sys:mcp:enable": true, "sys:mcp:revoke": true, "sys:mcp:tool": true,
	"sys:cli:status": true, "sys:cli:install": true, "sys:cli:uninstall": true,
}

func admitDevice(ctx context.Context, name string) error {
	if !deviceCommands[name] {
		return nil
	}
	if kernel.AtDevice(ctx) {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "%s answers only the person at this device, through a window or the command line", name)
}

func (a *App) refuseUnruled(ctx context.Context, name string, p kernel.Principal) error {
	if scorixOwn(name) || a.Authz() == nil || atThisDevice(ctx, p) {
		return nil
	}
	a.mu.Lock()
	_, ruled := a.rules[name]
	a.mu.Unlock()
	if ruled {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "%s has no rule, so it names no permission and is not anonymous, and only the person at this device may call it", name)
}

func errNoPrincipal(name string) error {
	return fault.Errorf(fault.CodeUnauthenticated, "%s came in with no caller named; only an in-process call may", name)
}

func inProcess(ctx context.Context) context.Context {
	if _, named := kernel.PrincipalFrom(ctx); named || kernel.ViaFrom(ctx) != "" {
		return ctx
	}
	return kernel.WithVia(ctx, kernel.ViaInternal)
}

func resourceOf(ctx context.Context, rule kernel.Rule) kernel.Resource {
	if rule.Resource.Type == "" {
		return kernel.Resource{}
	}
	fields, ok := kernel.RequestFrom(ctx)
	if !ok {
		return kernel.Resource{Type: rule.Resource.Type}
	}
	id, _ := fields.Field(rule.Resource.Field)
	return kernel.Resource{Type: rule.Resource.Type, ID: id}
}

type auditDataKey struct{}

func (a *App) authzAudit(ctx context.Context, rec kernel.Audit) {
	if data, ok := ctx.Value(auditDataKey{}).(json.RawMessage); ok && rec.Request == nil && rec.Body == nil {
		rec.Body = a.auditBody(rec.Procedure, data)
	}
	a.audit(ctx, rec)
}

func (a *App) audit(ctx context.Context, rec kernel.Audit) {
	var logged bool
	if au, ok := a.auth.(AuthAudit); ok {
		logged = au.Audit(ctx, rec)
	}
	if a.opts.Audit != nil {
		a.opts.Audit(ctx, rec)
		return
	}
	if logged {
		return
	}
	fields := []any{"transport", rec.Transport, "procedure", rec.Procedure, "principal", string(rec.Principal.Kind) + ":" + rec.Principal.ID, "duration", rec.Duration, "ok", rec.Err == nil}
	if rec.Err != nil {
		fields = append(fields, "error", rec.Err.Error())
	}
	if rec.Decision != "" {
		fields = append(fields, "decision", rec.Decision)
	}
	logger.Info("audit", fields...)
}

const maxCanChecks = 100

func (a *App) registerAuthCommands() {
	a.reg.Command("sys:auth:me", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		p, ok := kernel.PrincipalFrom(ctx)
		if !ok {
			p = LocalPrincipal()
		}
		info, _ := kernel.AuthInfoFrom(ctx)
		me := &pb.AuthMe{Kind: string(p.Kind), Id: p.ID, Via: string(kernel.ViaFrom(ctx)), Acr: info.Acr, Methods: info.Amr}
		for _, q := range kernel.ActFrom(ctx) {
			me.Act = append(me.Act, string(q.Kind)+":"+q.ID)
		}
		me.Permissions, me.PermissionsKnown = a.globalPermissions(ctx, p)
		if page, ok := a.auth.(SignInPage); ok && kernel.ViaFrom(ctx) == kernel.ViaWebSocket {
			me.SignIn = page.SignInPath()
		}
		return encodeReply(me)
	})
	a.Rule("sys:auth:me", kernel.Rule{Effect: kernel.EffectReadonly})
	a.reg.Command("sys:auth:can", func(ctx context.Context, data json.RawMessage, _ ipc.Stream) (any, error) {
		req := &pb.CanRequest{}
		if err := decodeRequest(data, req); err != nil {
			return nil, err
		}
		return can(ctx, req.GetChecks())
	})
	a.Rule("sys:auth:can", kernel.Rule{Effect: kernel.EffectReadonly})
}

func can(ctx context.Context, checks []*pb.CanCheck) (any, error) {
	if len(checks) > maxCanChecks {
		return nil, fault.Errorf(fault.CodeInvalid, "sys:auth:can answers at most %d checks at once", maxCanChecks).With("max", int64(maxCanChecks))
	}
	out := &pb.CanResponse{Results: make([]bool, len(checks))}
	for i, c := range checks {
		if c.GetPermission() == "" || (c.GetResourceId() != "" && c.GetResourceType() == "") {
			return nil, fault.Errorf(fault.CodeInvalid, "check %d needs a permission, and a resource_type with its resource_id", i)
		}
		err := kernel.Can(ctx, c.GetPermission(), kernel.Resource{Type: c.GetResourceType(), ID: c.GetResourceId()})
		switch {
		case err == nil:
			out.Results[i] = true
		case fault.CodeOf(err) != fault.CodeDenied && fault.CodeOf(err) != fault.CodeStepUp:
			return nil, err
		}
	}
	return encodeReply(out)
}

func decodeRequest(data json.RawMessage, into proto.Message) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(data, into); err != nil {
		return fault.Errorf(fault.CodeInvalid, "the request does not fit %s: %v", into.ProtoReflect().Descriptor().Name(), err)
	}
	return nil
}

func encodeReply(m proto.Message) (any, error) {
	b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(m)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}
