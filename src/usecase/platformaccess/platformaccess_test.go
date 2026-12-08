package platformaccess

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

type fakeGroups struct {
	byTenant map[string][]string
	calls    int
	err      error
}

func (f *fakeGroups) ListByTenant(_ context.Context, tenantID string) ([]models.TenantGroup, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	var out []models.TenantGroup
	for _, id := range f.byTenant[tenantID] {
		out = append(out, models.TenantGroup{ID: id})
	}
	return out, nil
}

func catalog() []models.Platform {
	return []models.Platform{
		{ID: "x", Enabled: true},
		{ID: "tg", Enabled: true, AllowedGroupIDs: models.StringSlice{"internal"}},
		{ID: "off", Enabled: false},
		{ID: "beta", Enabled: true, AllowedGroupIDs: models.StringSlice{"beta", "internal"}},
	}
}

func ids(ps []models.Platform) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

func TestFilter(t *testing.T) {
	groups := &fakeGroups{byTenant: map[string][]string{"t-internal": {"internal"}, "t-beta": {"beta"}}}
	c := New(groups)
	cases := map[string][]string{
		"t-internal": {"x", "tg", "beta"},
		"t-beta":     {"x", "beta"},
		"t-other":    {"x"},
	}
	for tenant, want := range cases {
		got, err := c.Filter(tenantctx.With(t.Context(), tenant), catalog())
		if err != nil {
			t.Fatal(err)
		}
		if g := ids(got); !slices.Equal(g, want) {
			t.Errorf("%s: got %v, want %v", tenant, g, want)
		}
	}
	if groups.calls != len(cases) {
		t.Errorf("group lookups = %d, want one per Filter", groups.calls)
	}
}

func TestFilterSkipsLookupWithoutLimitedPlatforms(t *testing.T) {
	groups := &fakeGroups{}
	got, err := New(groups).Filter(tenantctx.With(t.Context(), "t"), []models.Platform{{ID: "x", Enabled: true}})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", ids(got), err)
	}
	if groups.calls != 0 {
		t.Fatalf("group lookups = %d, want 0", groups.calls)
	}
}

func TestNilCheckerHidesLimitedPlatforms(t *testing.T) {
	var c *Checker
	got, err := c.Filter(t.Context(), catalog())
	if err != nil {
		t.Fatal(err)
	}
	if g := ids(got); len(g) != 1 || g[0] != "x" {
		t.Fatalf("got %v, want [x]", g)
	}
}

func TestVisible(t *testing.T) {
	c := New(&fakeGroups{byTenant: map[string][]string{"t": {"internal"}}})
	ctx := tenantctx.With(t.Context(), "t")
	for _, p := range catalog() {
		got, err := c.Visible(ctx, &p)
		if err != nil {
			t.Fatal(err)
		}
		if want := p.ID != "off"; got != want {
			t.Errorf("%s: visible = %v, want %v", p.ID, got, want)
		}
	}
}

func TestVisibleLookupError(t *testing.T) {
	c := New(&fakeGroups{err: errors.New("db down")})
	p := models.Platform{Enabled: true, AllowedGroupIDs: models.StringSlice{"internal"}}
	if _, err := c.Visible(tenantctx.With(t.Context(), "t"), &p); err == nil {
		t.Fatal("want the lookup error")
	}
}
