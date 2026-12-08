// Package platformaccess decides which catalog platforms a workspace may see
// and use: enabled ones, limited to the platform's tenant groups when it names
// any.
package platformaccess

import (
	"context"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// GroupLister lists the tenant groups a workspace belongs to;
// repository.TenantGroupRepository satisfies it.
type GroupLister interface {
	ListByTenant(ctx context.Context, tenantID string) ([]models.TenantGroup, error)
}

// Checker answers visibility questions for the workspace in ctx. A nil
// Checker, or one without a GroupLister, treats every enabled platform that
// is open to all workspaces as visible and every group-limited one as hidden.
type Checker struct {
	groups GroupLister
}

// New returns a Checker reading memberships from groups.
func New(groups GroupLister) *Checker {
	return &Checker{groups: groups}
}

// GroupIDs returns the ids of the groups the workspace in ctx belongs to.
func (c *Checker) GroupIDs(ctx context.Context) ([]string, error) {
	if c == nil || c.groups == nil {
		return nil, nil
	}
	tenantID, ok := tenantctx.From(ctx)
	if !ok {
		return nil, nil
	}
	groups, err := c.groups.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(groups))
	for i, g := range groups {
		ids[i] = g.ID
	}
	return ids, nil
}

// Visible reports whether the workspace in ctx may see and use p.
func (c *Checker) Visible(ctx context.Context, p *models.Platform) (bool, error) {
	if !p.Enabled {
		return false, nil
	}
	if len(p.AllowedGroupIDs) == 0 {
		return true, nil
	}
	ids, err := c.GroupIDs(ctx)
	if err != nil {
		return false, err
	}
	return p.VisibleToGroups(ids), nil
}

// Filter keeps the platforms the workspace in ctx may see, in order.
func (c *Checker) Filter(ctx context.Context, ps []models.Platform) ([]models.Platform, error) {
	var ids []string
	loaded := false
	out := make([]models.Platform, 0, len(ps))
	for i := range ps {
		p := &ps[i]
		if !p.Enabled {
			continue
		}
		if len(p.AllowedGroupIDs) > 0 && !loaded {
			var err error
			if ids, err = c.GroupIDs(ctx); err != nil {
				return nil, err
			}
			loaded = true
		}
		if p.VisibleToGroups(ids) {
			out = append(out, *p)
		}
	}
	return out, nil
}
