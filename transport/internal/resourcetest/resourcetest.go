package resourcetest

import (
	"context"
	"sync"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

const Permission = "doc.read"

var (
	Read   = kernel.Rule{Permission: Permission, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}}
	Hidden = kernel.Rule{Permission: Permission, Resource: kernel.ResourceRef{Type: "doc", Field: "id"}, HideDenied: true}
	List   = kernel.Rule{Permission: Permission, ResourceList: "doc"}
)

type Policy struct {
	Grants []string
	Plan   kernel.Filter

	mu      sync.Mutex
	batches int
}

var (
	_ kernel.ResourcePolicy      = (*Policy)(nil)
	_ kernel.ResourcePlanner     = (*Policy)(nil)
	_ kernel.ResourceBatchPolicy = (*Policy)(nil)
)

func (p *Policy) Allow(context.Context, kernel.Principal, string) error { return nil }

func (p *Policy) AllowOn(_ context.Context, _ kernel.Principal, permission string, r kernel.Resource) error {
	if p.granted(r) {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "this call needs %s", permission)
}

func (p *Policy) PlanFor(context.Context, kernel.Principal, string, string) (kernel.Filter, error) {
	return p.Plan, nil
}

func (p *Policy) AllowMany(_ context.Context, _ kernel.Principal, _ string, rs []kernel.Resource) ([]bool, error) {
	p.mu.Lock()
	p.batches++
	p.mu.Unlock()
	out := make([]bool, len(rs))
	for i, r := range rs {
		out[i] = p.granted(r)
	}
	return out, nil
}

func (p *Policy) Batches() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.batches
}

func (p *Policy) granted(r kernel.Resource) bool {
	for _, g := range p.Grants {
		if r.Type+":"+r.ID == g {
			return true
		}
	}
	return false
}
