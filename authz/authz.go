// Package authz decides whether a subject may take an action on a resource through a
// pluggable Engine, as the kernel.Policy, ResourcePolicy and ResourcePlanner of a service.
package authz

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tradalab/scorix/kernel"
)

// Entity is an AuthZEN subject or resource; the zero Entity as a resource means none.
type Entity struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Properties map[string]any `json:"properties,omitempty"`
}

// Request asks whether Subject may take Action (a permission name) on Resource.
type Request struct {
	Subject  Entity         `json:"subject"`
	Action   string         `json:"action"`
	Resource Entity         `json:"resource"`
	Context  map[string]any `json:"context,omitempty"`
}

// Decision is an Engine's answer; Reason says why, such as a role name or engine_error.
// Context explains it as the AuthZEN decision context does: which grant allowed, or what the
// engine itself returned. It is never needed to enforce the decision.
type Decision struct {
	Allow   bool           `json:"allow"`
	Reason  string         `json:"reason,omitempty"`
	Context map[string]any `json:"context,omitempty"`
	// Code is Reason as a stable code a UI translates, such as superuser or no_role, filled by
	// Params; empty when the engine gives only text.
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
}

// Engine decides one Request. An error is a failure to decide, never a refusal.
type Engine interface {
	Check(ctx context.Context, r Request) (Decision, error)
}

// Batcher decides many Requests at once, one Decision per Request in the same order.
type Batcher interface {
	CheckMany(ctx context.Context, rs []Request) ([]Decision, error)
}

// Page asks for at most Limit items after Token; a returned Page with an empty Token is the last.
type Page struct {
	Token string
	Limit int
}

// Lister lists the ids of resources of typ that subject may take action on.
type Lister interface {
	List(ctx context.Context, subject Entity, action, typ string, page Page) ([]string, Page, error)
}

// RoleExcluder is an Engine that can decide r as if its subject did not hold role anywhere.
type RoleExcluder interface {
	CheckWithout(ctx context.Context, r Request, role string) (Decision, error)
}

// Planner turns what subject may take action on among resources of typ into a filter.
type Planner interface {
	Plan(ctx context.Context, subject Entity, action, typ string) (kernel.Filter, error)
}

// Tuple says Subject holds Relation (a role name) on Resource, until Expires when it is set.
type Tuple struct {
	Subject  Entity
	Relation string
	Resource Entity
	Expires  time.Time
}

// ErrNoExpiry is a Grant of a Tuple with Expires on an Engine that cannot let a tuple expire.
var ErrNoExpiry = errors.New("authz: this engine cannot keep a grant that expires; grant it without an expiry")

// Sweeper deletes the tuples and role bindings whose expiry is at or before now, which every
// read already ignores, and says how many it deleted.
type Sweeper interface {
	SweepExpired(ctx context.Context, now time.Time) (int, error)
}

// TupleQuery picks tuples; an empty field matches any value.
type TupleQuery struct {
	Subject  Entity
	Relation string
	Resource Entity
	Page     Page
}

// Enumerator names every permission subject holds with no resource, as Check would allow it.
type Enumerator interface {
	Permissions(ctx context.Context, subject Entity) ([]string, error)
}

// Writer keeps the tuples an Engine decides from. Tuples returns a page and the next token.
type Writer interface {
	Grant(ctx context.Context, t Tuple) error
	Revoke(ctx context.Context, t Tuple) error
	Tuples(ctx context.Context, q TupleQuery) ([]Tuple, string, error)
}

// Hierarchy keeps which resource sits in which, so a grant on a parent reaches its children.
// Parents is child's direct parents; setting a link twice or deleting a missing one is no error.
type Hierarchy interface {
	SetParent(ctx context.Context, child, parent Entity) error
	DeleteParent(ctx context.Context, child, parent Entity) error
	Parents(ctx context.Context, child Entity) ([]Entity, error)
}

// Role is a declared role: the permissions it grants.
type Role struct {
	Name        string
	Permissions []string
	Description string
}

// Mode is how an Authorizer applies its Engine's decisions.
type Mode string

const (
	Enforcing  Mode = "enforcing"
	Permissive Mode = "permissive"
	Disabled   Mode = "disabled"
)

// ParseMode reads SCORIX_AUTHZ_MODE; empty is Enforcing.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(strings.TrimSpace(s)); m {
	case "":
		return Enforcing, nil
	case Enforcing, Permissive, Disabled:
		return m, nil
	}
	return "", fmt.Errorf("authz: mode %q: want enforcing, permissive or disabled", s)
}

// SubjectFunc adds properties, such as roles, teams and groups, to the subject of p.
type SubjectFunc func(ctx context.Context, p kernel.Principal) (map[string]any, error)
