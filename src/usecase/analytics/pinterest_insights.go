package analytics

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
)

// PinterestInsights reads a Pinterest account's totals (and daily values when
// series is set) for [from, to], from clamped to the 89 days Pinterest keeps.
// Like the other live reads it is cached when the service has a cache, and
// reads ReasonNotConfigured or ReasonAddonRequired instead of failing.
func (s *Service) PinterestInsights(ctx context.Context, accountID string, from, to time.Time, series bool) (zernio.AccountInsights, string, error) {
	if s.Zernio == nil || s.ProfileID == nil {
		return zernio.AccountInsights{}, ReasonNotConfigured, nil
	}
	if profile, err := s.ProfileID(ctx); err != nil || profile == "" {
		return zernio.AccountInsights{}, ReasonNotConfigured, err
	}
	from, to = ClampPinterestRange(from, to, time.Now().UTC())
	load := func(ctx context.Context) (any, error) {
		return s.Zernio.GetPinterestAccountInsights(ctx, accountID, from, to, series)
	}
	var (
		v   any
		err error
	)
	if s.InsightCache != nil {
		key := strings.Join([]string{"pinterest-insights", accountID, from.Format(time.DateOnly), to.Format(time.DateOnly), strconv.FormatBool(series)}, "\x00")
		v, err = s.InsightCache(ctx, key, load)
	} else {
		v, err = load(ctx)
	}
	if errors.Is(err, zernio.ErrAnalyticsUnavailable) {
		return zernio.AccountInsights{}, ReasonAddonRequired, nil
	}
	if err != nil {
		return zernio.AccountInsights{}, "", fmt.Errorf("%w: %w", ErrUpstream, err)
	}
	out, _ := v.(zernio.AccountInsights)
	return out, "", nil
}

// ClampPinterestRange keeps [from, to] inside the days Pinterest serves: to
// no later than today, from no earlier than 89 days ago and no later than to.
// A zero from means 30 days before to.
func ClampPinterestRange(from, to, now time.Time) (time.Time, time.Time) {
	today := now.Truncate(24 * time.Hour)
	if to.IsZero() || to.After(today) {
		to = today
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, -30)
	}
	if oldest := today.AddDate(0, 0, -zernio.PinterestInsightsMaxDays); from.Before(oldest) {
		from = oldest
	}
	if from.After(to) {
		from = to
	}
	return from, to
}
