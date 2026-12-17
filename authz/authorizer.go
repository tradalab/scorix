package authz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

// Options tune an Authorizer. CacheTTL 0 is DefaultCacheTTL and negative turns the cache off;
// Timeout 0 is 2s. Superuser names the role that passes every check, each use sent to Auditor.
// RequireDeclared makes Validate refuse a rule with neither a permission nor anonymous.
type Options struct {
	Mode            Mode
	Superuser       string
	CacheTTL        time.Duration
	Timeout         time.Duration
	Roles           []Role
	RequireDeclared bool
	Subject         SubjectFunc
	// Enrich, when set, changes each subject last; its error fails the subject as Subject's does.
	Enrich  func(ctx context.Context, e *Entity) error
	Auditor kernel.Auditor
	// Allowed, when set, sees each decision that lets Allow, AllowOn or AllowMany through; its
	// error refuses the call, or the whole listing for AllowMany.
	Allowed func(ctx context.Context, d Decision) error
	// Bus, when set, carries Forget to the other replicas and theirs to this one; Close stops it.
	Bus Bus
}

const (
	// DefaultCacheTTL is how long an Authorizer keeps a decision when Options.CacheTTL is 0.
	DefaultCacheTTL = 30 * time.Second
	defaultTimeout  = 2 * time.Second
	maxCached       = 10000
	maxListed       = 1000

	ReasonSuperuser   = "superuser"
	ReasonDisabled    = "disabled"
	ReasonEngineError = "engine_error"
	ReasonPermissive  = "permissive"
)

// Authorizer applies an Engine to calls under Options: a kernel.Policy, ResourcePolicy and
// ResourcePlanner. An engine error or timeout denies with reason engine_error.
type Authorizer struct {
	e   Engine
	o   Options
	now func() time.Time

	mu    sync.Mutex
	cache map[string]cached
	gen   atomic.Uint64
	stop  func()

	labelMu sync.Mutex
	labels  map[string]bool
}

type cached struct {
	d   Decision
	exp time.Time
}

var (
	_ kernel.Policy              = (*Authorizer)(nil)
	_ kernel.ResourcePolicy      = (*Authorizer)(nil)
	_ kernel.ResourcePlanner     = (*Authorizer)(nil)
	_ kernel.ResourceBatchPolicy = (*Authorizer)(nil)
	_ Engine                     = (*Authorizer)(nil)
	_ Batcher                    = (*Authorizer)(nil)
)

// New is an Authorizer over e; an empty Mode is Enforcing. It panics on any Mode other than
// Enforcing, Permissive or Disabled.
func New(e Engine, o Options) *Authorizer {
	switch o.Mode {
	case "":
		o.Mode = Enforcing
	case Enforcing, Permissive, Disabled:
	default:
		panic(fmt.Sprintf("authz: Options.Mode %q is not enforcing, permissive or disabled", o.Mode))
	}
	if o.CacheTTL == 0 {
		o.CacheTTL = DefaultCacheTTL
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	if s, ok := e.(SubjectSource); ok && o.Subject == nil {
		o.Subject = s.SubjectOf
	}
	a := &Authorizer{e: e, o: o, now: time.Now, cache: map[string]cached{}, stop: func() {}}
	if o.Bus != nil {
		a.stop = o.Bus.Subscribe(func(kind, _ string) {
			if kind == InvalidateDecisions || kind == InvalidateAll {
				a.drop()
			}
		})
	}
	return a
}

func (a *Authorizer) lenient() bool {
	return a.o.Mode == Permissive || a.o.Mode == Disabled
}

func (a *Authorizer) Allow(ctx context.Context, p kernel.Principal, permission string) error {
	return a.allowOn(ctx, p, permission, Entity{})
}

func (a *Authorizer) AllowOn(ctx context.Context, p kernel.Principal, permission string, r kernel.Resource) error {
	return a.allowOn(ctx, p, permission, Entity{Type: r.Type, ID: r.ID})
}

// AllowMany is AllowOn for each of rs in one CheckMany; a subject that cannot be read
// fails the call with fault.CodeDenied in enforcing mode and allows them all otherwise.
func (a *Authorizer) AllowMany(ctx context.Context, p kernel.Principal, permission string, rs []kernel.Resource) ([]bool, error) {
	allowed := make([]bool, len(rs))
	subject, err := a.Subject(ctx, p)
	if err != nil {
		observe.Log(ctx).Warn("authz: the subject could not be read", "mode", string(a.o.Mode), "error", err.Error())
		if !a.lenient() {
			return nil, refuse(permission, Decision{Code: ReasonEngineError})
		}
		for i := range allowed {
			allowed[i] = true
		}
		return allowed, nil
	}
	reqs := make([]Request, len(rs))
	cc := CallContext(ctx)
	for i, r := range rs {
		reqs[i] = Request{Subject: subject, Action: permission, Resource: Entity{Type: r.Type, ID: r.ID}, Context: cc}
	}
	ds, _ := a.CheckMany(ctx, reqs)
	for i, d := range ds {
		if err := a.admit(ctx, reqs[i], d); err != nil {
			return nil, err
		}
		allowed[i] = d.Allow
	}
	return allowed, nil
}

func (a *Authorizer) allowed(ctx context.Context, d Decision) error {
	if !d.Allow || a.o.Allowed == nil {
		return nil
	}
	return a.o.Allowed(ctx, d)
}

func (a *Authorizer) allowOn(ctx context.Context, p kernel.Principal, permission string, r Entity) error {
	req, err := a.Request(ctx, p, permission, r)
	if err != nil {
		observe.Log(ctx).Warn("authz: the subject could not be read", "mode", string(a.o.Mode), "error", err.Error())
		if a.lenient() {
			return nil
		}
		return refuse(permission, Decision{Code: ReasonEngineError})
	}
	d, _ := a.Check(ctx, req)
	if d.Allow {
		return a.admit(ctx, req, d)
	}
	observe.Log(ctx).Debug("authz: denied", "action", permission, "reason", d.Reason)
	return refuse(permission, d)
}

func (a *Authorizer) admit(ctx context.Context, r Request, d Decision) error {
	err := a.allowed(ctx, d)
	if err == nil || d.Reason != ReasonSuperuser {
		return err
	}
	ex, ok := a.e.(RoleExcluder)
	if !ok {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, a.o.Timeout)
	defer cancel()
	other, derr := ex.CheckWithout(tctx, r, a.o.Superuser)
	if derr != nil || !other.Allow || a.allowed(ctx, other) != nil {
		return err
	}
	return nil
}

func refuse(permission string, d Decision) error {
	err := fault.Errorf(fault.CodeDenied, "this call needs %s", permission).With("permission", permission)
	if d.Code != "" {
		err = err.With("reason", d.Code)
	}
	if user := d.Params["reason_user"]; user != "" {
		err = err.With("reason_user", user)
	}
	return err
}

// Request is the Request for p taking permission on r, its subject and context read from ctx.
func (a *Authorizer) Request(ctx context.Context, p kernel.Principal, permission string, r Entity) (Request, error) {
	subject, err := a.Subject(ctx, p)
	if err != nil {
		return Request{}, err
	}
	return Request{Subject: subject, Action: permission, Resource: r, Context: CallContext(ctx)}, nil
}

// Subject is p as an Entity of its kind, with Options.Subject's properties added.
func (a *Authorizer) Subject(ctx context.Context, p kernel.Principal) (Entity, error) {
	kind := string(p.Kind)
	if kind == "" {
		kind = string(kernel.Anonymous)
	}
	props := map[string]any{}
	if a.o.Subject != nil {
		extra, err := a.o.Subject(ctx, p)
		if err != nil {
			return Entity{}, fmt.Errorf("authz: subject %s:%s: %w", kind, p.ID, err)
		}
		for k, v := range extra {
			props[k] = v
		}
	}
	props["kind"] = kind
	e := Entity{Type: kind, ID: p.ID, Properties: props}
	if a.o.Enrich != nil {
		if err := a.o.Enrich(ctx, &e); err != nil {
			return Entity{}, fmt.Errorf("authz: enrich subject %s:%s: %w", kind, p.ID, err)
		}
	}
	return e, nil
}

// CallContext is the request context an Authorizer sends with each check: via, acr, amr,
// auth_time, act and procedure, as ctx carries them. Engines add it to Plan and List too.
func CallContext(ctx context.Context) map[string]any {
	c := map[string]any{}
	if v := kernel.ViaFrom(ctx); v != "" {
		c["via"] = string(v)
	}
	if info, ok := kernel.AuthInfoFrom(ctx); ok {
		if info.Acr != "" {
			c["acr"] = info.Acr
		}
		if len(info.Amr) > 0 {
			c["amr"] = info.Amr
		}
		if !info.AuthTime.IsZero() {
			c["auth_time"] = info.AuthTime.Unix()
		}
	}
	if chain := kernel.ActFrom(ctx); len(chain) > 0 {
		act := make([]string, len(chain))
		for i, p := range chain {
			act[i] = string(p.Kind) + ":" + p.ID
		}
		c["act"] = act
	}
	if proc := kernel.ProcedureFrom(ctx); proc != "" {
		c["procedure"] = proc
	}
	return c
}

// Check decides r under the Options: disabled allows, the superuser role allows, a cached
// decision is reused, and permissive mode turns a refusal into an allow. The error is always nil.
func (a *Authorizer) Check(ctx context.Context, r Request) (Decision, error) {
	ds, _ := a.CheckMany(ctx, []Request{r})
	return ds[0], nil
}

// CheckMany is Check for each of rs, through the Engine's Batcher when it has one. The error is always nil.
func (a *Authorizer) CheckMany(ctx context.Context, rs []Request) ([]Decision, error) {
	out := make([]Decision, len(rs))
	keys := make([]string, len(rs))
	var pending []int
	for i, r := range rs {
		switch {
		case a.o.Mode == Disabled:
			out[i] = Decision{Allow: true, Reason: ReasonDisabled}
		case a.superuser(r.Subject):
			a.auditSuperuser(ctx, r.Subject)
			out[i] = a.superuserDecision()
		default:
			keys[i] = cacheKey(r)
			if d, ok := a.cached(keys[i]); ok {
				out[i] = d
				continue
			}
			pending = append(pending, i)
		}
	}
	if len(pending) > 0 {
		batch := make([]Request, len(pending))
		for j, i := range pending {
			batch[j] = rs[i]
		}
		gen := a.gen.Load()
		ds, err := a.decide(ctx, batch)
		for j, i := range pending {
			if err != nil {
				out[i] = Decision{Reason: ReasonEngineError, Code: ReasonEngineError}
				observe.Log(ctx).Warn("authz: the engine failed, so the call is denied", "action", rs[i].Action, "error", err.Error())
				continue
			}
			out[i] = ds[j]
			a.store(keys[i], ds[j], gen)
		}
	}
	if a.o.Mode == Permissive {
		for i, d := range out {
			if !d.Allow {
				a.audit(ctx, rs[i].Subject, "permissive_deny")
				observe.Log(ctx).Warn("authz: permissive mode let a denied call through", "action", rs[i].Action,
					"subject", rs[i].Subject.Type+":"+rs[i].Subject.ID, "resource", rs[i].Resource.Type+":"+rs[i].Resource.ID, "reason", d.Reason)
				out[i] = Decision{Allow: true, Reason: ReasonPermissive}
			}
		}
	}
	for i, d := range out {
		decision := "deny"
		if d.Allow {
			decision = "allow"
		}
		observe.Count(ctx, MetricDecisions, observe.Label{Key: "decision", Value: decision}, observe.Label{Key: "permission", Value: a.label(rs[i].Action)})
	}
	return out, nil
}

// MetricDecisions counts every decision Check and CheckMany return, labelled decision (allow or
// deny) and permission, through observe.Metrics; past 1000 distinct permissions the label is other.
const MetricDecisions = "scorix.authz.decisions"

const maxPermissionLabels = 1000

func (a *Authorizer) label(permission string) string {
	a.labelMu.Lock()
	defer a.labelMu.Unlock()
	if a.labels[permission] {
		return permission
	}
	if len(a.labels) >= maxPermissionLabels {
		return "other"
	}
	if a.labels == nil {
		a.labels = map[string]bool{}
	}
	a.labels[permission] = true
	return permission
}

// Explain decides r as Check would, but never from the cache and without permissive mode
// turning a refusal into an allow, so Context says what the Engine itself answered.
func (a *Authorizer) Explain(ctx context.Context, r Request) Decision {
	switch {
	case a.o.Mode == Disabled:
		return Decision{Allow: true, Reason: ReasonDisabled, Code: ReasonDisabled, Context: map[string]any{"mode": string(Disabled)}}
	case a.superuser(r.Subject):
		return Decision{Allow: true, Reason: ReasonSuperuser, Code: ReasonSuperuser, Context: map[string]any{"superuser": a.o.Superuser}}
	}
	ds, err := a.decide(ctx, []Request{r})
	if err != nil {
		return Decision{Reason: ReasonEngineError, Code: ReasonEngineError, Context: map[string]any{"error": err.Error()}}
	}
	d := ds[0]
	if a.o.Mode == Permissive {
		c := map[string]any{}
		for k, v := range d.Context {
			c[k] = v
		}
		c["mode"] = string(Permissive)
		d.Context = c
	}
	return d
}

func (a *Authorizer) decide(ctx context.Context, rs []Request) ([]Decision, error) {
	ctx, cancel := context.WithTimeout(ctx, a.o.Timeout)
	defer cancel()
	type result struct {
		ds  []Decision
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				observe.Log(ctx).Error("authz: the engine panicked", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				done <- result{nil, fmt.Errorf("authz: the engine panicked: %v", p)}
			}
		}()
		ds, err := a.engineMany(ctx, rs)
		done <- result{ds, err}
	}()
	select {
	case r := <-done:
		if r.err == nil && len(r.ds) != len(rs) {
			r.err = fmt.Errorf("authz: the engine answered %d of %d requests", len(r.ds), len(rs))
		}
		return r.ds, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("authz: the engine did not answer: %w", ctx.Err())
	}
}

func (a *Authorizer) engineMany(ctx context.Context, rs []Request) ([]Decision, error) {
	if b, ok := a.e.(Batcher); ok && len(rs) > 1 {
		return b.CheckMany(ctx, rs)
	}
	out := make([]Decision, len(rs))
	for i, r := range rs {
		d, err := a.e.Check(ctx, r)
		if err != nil {
			return nil, err
		}
		out[i] = d
	}
	return out, nil
}

func (a *Authorizer) superuser(subject Entity) bool {
	if a.o.Superuser == "" {
		return false
	}
	switch roles := subject.Properties["roles"].(type) {
	case []string:
		return slices.Contains(roles, a.o.Superuser)
	case []any:
		return slices.Contains(roles, any(a.o.Superuser))
	}
	return false
}

// Superuser reports whether p holds the Options.Superuser role and Options.Allowed lets that
// through; the error is the subject's or Allowed's, such as a step-up.
func (a *Authorizer) Superuser(ctx context.Context, p kernel.Principal) (bool, error) {
	if a.o.Superuser == "" {
		return false, nil
	}
	subject, err := a.Subject(ctx, p)
	if err != nil || !a.superuser(subject) {
		return false, err
	}
	if err := a.allowed(ctx, a.superuserDecision()); err != nil {
		return false, err
	}
	return true, nil
}

func (a *Authorizer) superuserDecision() Decision {
	return Decision{Allow: true, Reason: ReasonSuperuser, Context: map[string]any{"superuser": a.o.Superuser}}
}

func (a *Authorizer) auditSuperuser(ctx context.Context, subject Entity) {
	if kernel.FirstInCall(ctx, "authz:"+ReasonSuperuser) {
		a.audit(ctx, subject, ReasonSuperuser)
	}
}

func (a *Authorizer) audit(ctx context.Context, subject Entity, decision string) {
	if a.o.Auditor == nil {
		return
	}
	a.o.Auditor(ctx, kernel.Audit{
		Transport: string(kernel.ViaFrom(ctx)),
		Procedure: kernel.ProcedureFrom(ctx),
		Principal: kernel.Principal{Kind: kernel.Kind(subject.Type), ID: subject.ID},
		Decision:  decision,
	})
}

func cacheKey(r Request) string {
	b, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(b)
}

func (a *Authorizer) cached(key string) (Decision, bool) {
	if key == "" || a.o.CacheTTL < 0 {
		return Decision{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.cache[key]
	if !ok || !a.now().Before(c.exp) {
		return Decision{}, false
	}
	return c.d, true
}

func (a *Authorizer) store(key string, d Decision, gen uint64) {
	if key == "" || a.o.CacheTTL < 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gen.Load() != gen {
		return
	}
	now := a.now()
	if len(a.cache) >= maxCached {
		for k, c := range a.cache {
			if !now.Before(c.exp) {
				delete(a.cache, k)
			}
		}
		if len(a.cache) >= maxCached {
			a.cache = map[string]cached{}
		}
	}
	a.cache[key] = cached{d: d, exp: now.Add(a.o.CacheTTL)}
}

// Forget drops every cached decision, such as after a grant or role binding changes, here and
// through Options.Bus on every other replica.
func (a *Authorizer) Forget() {
	a.drop()
	if a.o.Bus == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.o.Timeout)
	defer cancel()
	if err := a.o.Bus.Publish(ctx, InvalidateDecisions, ""); err != nil {
		observe.Log(ctx).Warn("authz: other replicas were not told to forget their decisions", "error", err.Error())
	}
}

func (a *Authorizer) drop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cache = map[string]cached{}
	a.gen.Add(1)
}

// Close stops listening on Options.Bus.
func (a *Authorizer) Close() { a.stop() }

// Generation counts Forget calls, so decisions cached outside the Authorizer know to drop.
func (a *Authorizer) Generation() uint64 { return a.gen.Load() }

func (a *Authorizer) PlanFor(ctx context.Context, p kernel.Principal, permission, typ string) (kernel.Filter, error) {
	subject, err := a.Subject(ctx, p)
	if err != nil {
		observe.Log(ctx).Warn("authz: the subject could not be read", "mode", string(a.o.Mode), "error", err.Error())
		if a.lenient() {
			return kernel.Filter{Kind: kernel.FilterAlways}, nil
		}
		return kernel.Filter{}, refuse(permission, Decision{Code: ReasonEngineError})
	}
	return a.Plan(ctx, subject, permission, typ)
}

// Plan is the filter of resources of typ subject may take action on: the Engine's Planner,
// else its Lister (over 1000 ids is a check filter), else a check filter. Options.Allowed sees
// the decision behind any other filter; with no global allow the filter becomes a check filter.
func (a *Authorizer) Plan(ctx context.Context, subject Entity, action, typ string) (kernel.Filter, error) {
	switch {
	case a.o.Mode == Disabled:
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	case a.superuser(subject):
		a.auditSuperuser(ctx, subject)
		if err := a.admit(ctx, Request{Subject: subject, Action: action, Context: CallContext(ctx)}, a.superuserDecision()); err != nil {
			return kernel.Filter{}, err
		}
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	}
	tctx, cancel := context.WithTimeout(ctx, a.o.Timeout)
	defer cancel()
	f, err := a.plan(tctx, subject, action, typ)
	if err == nil {
		err = tctx.Err()
	}
	if a.o.Mode == Permissive && (err != nil || f.Kind != kernel.FilterAlways) {
		a.audit(ctx, subject, "permissive_deny")
		observe.Log(ctx).Warn("authz: permissive mode let a narrowed listing see everything", "action", action, "type", typ)
		return kernel.Filter{Kind: kernel.FilterAlways}, nil
	}
	if err != nil {
		observe.Log(ctx).Warn("authz: the engine failed to plan, so the listing is denied", "action", action, "type", typ, "error", err.Error())
		return kernel.Filter{}, refuse(action, Decision{Code: ReasonEngineError})
	}
	return a.planAllowed(ctx, subject, action, f)
}

func (a *Authorizer) planAllowed(ctx context.Context, subject Entity, action string, f kernel.Filter) (kernel.Filter, error) {
	if a.o.Allowed == nil || f.Kind == kernel.FilterCheck || f.Kind == kernel.FilterNever {
		return f, nil
	}
	r := Request{Subject: subject, Action: action, Context: CallContext(ctx)}
	d, _ := a.Check(ctx, r)
	if !d.Allow {
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	}
	if err := a.admit(ctx, r, d); err != nil {
		return kernel.Filter{}, err
	}
	return f, nil
}

var errTooMany = errors.New("authz: too many ids to list")

func (a *Authorizer) plan(ctx context.Context, subject Entity, action, typ string) (kernel.Filter, error) {
	if p, ok := a.e.(Planner); ok {
		return p.Plan(ctx, subject, action, typ)
	}
	l, ok := a.e.(Lister)
	if !ok {
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	}
	ids, err := listAll(ctx, l, subject, action, typ)
	switch {
	case errors.Is(err, errTooMany):
		return kernel.Filter{Kind: kernel.FilterCheck}, nil
	case err != nil:
		return kernel.Filter{}, err
	case len(ids) == 0:
		return kernel.Filter{Kind: kernel.FilterNever}, nil
	}
	return kernel.Filter{Kind: kernel.FilterIDs, IDs: ids}, nil
}

func listAll(ctx context.Context, l Lister, subject Entity, action, typ string) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	page := Page{Limit: maxListed + 1}
	for range maxListed + 1 {
		got, next, err := l.List(ctx, subject, action, typ, page)
		if err != nil {
			return nil, err
		}
		for _, id := range got {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if len(ids) > maxListed {
			return nil, errTooMany
		}
		if next.Token == "" {
			sort.Strings(ids)
			return ids, nil
		}
		page = Page{Token: next.Token, Limit: maxListed + 1 - len(ids)}
	}
	return nil, errTooMany
}

// Validate checks rules and events, keyed by procedure and event name, against the Options:
// with RequireDeclared each rule needs a permission or anonymous, and with Roles each
// permission of either needs a role or a Superuser.
func (a *Authorizer) Validate(rules, events map[string]kernel.Rule) error {
	held := map[string]bool{}
	for _, r := range a.o.Roles {
		for _, p := range r.Permissions {
			held[p] = true
		}
	}
	unheld := func(perm string) bool {
		return perm != "" && len(a.o.Roles) > 0 && !held[perm] && a.o.Superuser == ""
	}
	var errs []error
	for _, proc := range sortedKeys(rules) {
		r := rules[proc]
		switch {
		case r.Permission == "" && !r.Anonymous && a.o.RequireDeclared:
			errs = append(errs, fmt.Errorf("authz: %s names no permission and is not anonymous, so anyone signed in may call it", proc))
		case unheld(r.Permission):
			errs = append(errs, fmt.Errorf("authz: %s needs %s, which no declared role grants", proc, r.Permission))
		}
	}
	for _, name := range sortedKeys(events) {
		if perm := events[name].Permission; unheld(perm) {
			errs = append(errs, fmt.Errorf("authz: event %s goes to holders of %s, which no declared role grants", name, perm))
		}
	}
	return errors.Join(errs...)
}

func sortedKeys(m map[string]kernel.Rule) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Permissions is what p holds everywhere among declared, sorted, and false when the Engine
// is no Enumerator. Disabled and permissive modes and the Superuser hold all of declared; what
// Options.Allowed refuses is left out, unless a RoleExcluder still allows it as Allow would.
func (a *Authorizer) Permissions(ctx context.Context, p kernel.Principal, declared []string) ([]string, bool) {
	all := slices.Clone(declared)
	sort.Strings(all)
	if a.lenient() {
		return all, true
	}
	subject, err := a.Subject(ctx, p)
	if err != nil {
		observe.Log(ctx).Warn("authz: the subject could not be read", "mode", string(a.o.Mode), "error", err.Error())
		return []string{}, false
	}
	if a.superuser(subject) {
		if a.allowed(ctx, a.superuserDecision()) == nil {
			return all, true
		}
		return a.heldWithoutSuperuser(ctx, subject, all)
	}
	en, ok := a.e.(Enumerator)
	if !ok {
		return []string{}, false
	}
	tctx, cancel := context.WithTimeout(ctx, a.o.Timeout)
	defer cancel()
	got, err := en.Permissions(tctx, subject)
	if err != nil {
		observe.Log(ctx).Warn("authz: the engine could not list permissions", "error", err.Error())
		return []string{}, false
	}
	out := []string{}
	for _, perm := range all {
		if slices.Contains(got, perm) && a.heldAllowed(ctx, subject, perm) {
			out = append(out, perm)
		}
	}
	return out, true
}

func (a *Authorizer) heldWithoutSuperuser(ctx context.Context, subject Entity, all []string) ([]string, bool) {
	out := []string{}
	if _, ok := a.e.(RoleExcluder); !ok {
		return out, true
	}
	ctx, cancel := context.WithTimeout(ctx, a.o.Timeout)
	defer cancel()
	for _, perm := range all {
		if a.admit(ctx, Request{Subject: subject, Action: perm, Context: CallContext(ctx)}, a.superuserDecision()) == nil {
			out = append(out, perm)
		}
	}
	if ctx.Err() != nil {
		return []string{}, false
	}
	return out, true
}

func (a *Authorizer) heldAllowed(ctx context.Context, subject Entity, perm string) bool {
	if a.o.Allowed == nil {
		return true
	}
	d, _ := a.Check(ctx, Request{Subject: subject, Action: perm, Context: CallContext(ctx)})
	return d.Allow && a.allowed(ctx, d) == nil
}
