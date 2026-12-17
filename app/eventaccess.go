package app

import (
	"encoding/json"
	"time"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/logger"
)

const maxSeenDecisions = 1000

type outbound struct {
	msg    []byte
	access eventAccess
}

type eventAccess struct {
	permission string
	resource   kernel.Resource
	unread     bool
}

type seenDecision struct {
	allow bool
	gen   uint64
	until time.Time
}

// EventRule limits event name to frontends whose caller holds rule.Permission, on the resource
// rule.Resource reads from the payload when it names one; the other Rule fields are not used.
// Codegen calls it for every out event whose (scorix.v1.event) names a permission.
func (a *App) EventRule(name string, rule kernel.Rule) {
	a.mu.Lock()
	a.noteAuthName(func(n *authNames) *[]string { return &n.events }, name)
	if a.eventRules == nil {
		a.eventRules = map[string]kernel.Rule{}
	}
	a.eventRules[name] = rule
	a.mu.Unlock()
}

// EmitFor broadcasts event name only to frontends whose caller holds permission on r, decided
// as the gate decides a call; a desktop window gets it all, a frontend with no named caller none.
func (a *App) EmitFor(name string, data any, permission string, r kernel.Resource) {
	msg, _, err := a.eventEnvelope(name, data)
	if err != nil {
		logger.Error("app: emitFor marshal failed", "event", name, "err", err)
		return
	}
	a.broadcast(msg, eventAccess{permission: permission, resource: r})
}

// EmitToPrincipal queues event name for every frontend whose caller is p and reports how many, a
// frontend the event's EventRule then refuses included; a desktop window and a frontend with no
// named caller get nothing.
func (a *App) EmitToPrincipal(p kernel.Principal, name string, data any) int {
	msg, payload, err := a.eventEnvelope(name, data)
	if err != nil {
		logger.Error("app: emitToPrincipal marshal failed", "event", name, "err", err)
		return 0
	}
	access := a.accessOf(name, payload)
	a.mu.Lock()
	var to []*senderChan
	for _, s := range a.senders {
		if who, named := kernel.PrincipalFrom(s.who); named && who == p && !kernel.AtDevice(s.who) {
			to = append(to, s)
		}
	}
	a.mu.Unlock()
	for _, s := range to {
		s.offer(outbound{msg: msg, access: access})
	}
	return len(to)
}

func (a *App) accessOf(name string, payload json.RawMessage) eventAccess {
	a.mu.Lock()
	rule, ruled := a.eventRules[name]
	a.mu.Unlock()
	if !ruled || rule.Permission == "" {
		return eventAccess{}
	}
	ac := eventAccess{permission: rule.Permission}
	if rule.Resource.Type == "" {
		return ac
	}
	id, ok := kernel.JSONFields(payload).Field(rule.Resource.Field)
	if !ok || id == "" {
		logger.Warn("app: the event payload names no resource, so no checked frontend gets it", "event", name, "field", rule.Resource.Field)
		ac.unread = true
		return ac
	}
	ac.resource = kernel.Resource{Type: rule.Resource.Type, ID: id}
	return ac
}

func (a *App) mayReceive(s *senderChan, ac eventAccess) bool {
	if ac.permission == "" {
		return true
	}
	p, named := kernel.PrincipalFrom(s.who)
	if !named {
		return kernel.ViaFrom(s.who) == kernel.ViaInternal
	}
	if kernel.AtDevice(s.who) {
		return true
	}
	if ac.unread {
		return false
	}
	key := ac.permission + "\x00" + ac.resource.Type + "\x00" + ac.resource.ID
	gen := a.decisionGeneration()
	now := time.Now()
	if d, ok := s.seen[key]; ok && d.gen == gen && now.Before(d.until) {
		return d.allow
	}
	allow := kernel.Decide(s.who, p, a.policy(), ac.permission, ac.resource) == nil
	if s.seen == nil || len(s.seen) >= maxSeenDecisions {
		s.seen = map[string]seenDecision{}
	}
	s.seen[key] = seenDecision{allow: allow, gen: gen, until: now.Add(a.lifetimes().EventDecision)}
	return allow
}

type generational interface{ Generation() uint64 }

func (a *App) decisionGeneration() uint64 {
	switch pol := a.policy().(type) {
	case appPolicy:
		return pol.az.Generation()
	case generational:
		return pol.Generation()
	}
	return 0
}
