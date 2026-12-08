package zernio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// PinterestInsightMetrics are the account metrics Ogen reads: daily values
// from Pinterest, and the follower history from Zernio's snapshots.
var PinterestInsightMetrics = []string{
	"impressions", "engagements", "saves", "pin_clicks", "outbound_clicks",
	"follower_count", "followers_gained", "followers_lost",
}

// PinterestInsightsMaxDays is how far back Pinterest serves account metrics.
const PinterestInsightsMaxDays = 89

// InsightValue is one day of a metric.
type InsightValue struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

// InsightMetric is a metric's total over the range and, for a time series,
// its daily values.
type InsightMetric struct {
	Total  float64        `json:"total"`
	Values []InsightValue `json:"values,omitempty"`
}

// AccountInsights is Zernio's account-insights answer. A metric it couldn't
// serve is missing from Metrics and named in Unavailable, never a zero.
type AccountInsights struct {
	AccountID string `json:"accountId"`
	DateRange struct {
		Since string `json:"since"`
		Until string `json:"until"`
	} `json:"dateRange"`
	Metrics     map[string]InsightMetric `json:"metrics"`
	Unavailable []string                 `json:"unavailableMetrics,omitempty"`
}

// GetPinterestAccountInsights reads a Pinterest account's metrics for the days
// [from, to] (GET /analytics/pinterest/account-insights). series asks for the
// daily values too. Without the Analytics add-on it returns
// ErrAnalyticsUnavailable.
func (c *Client) GetPinterestAccountInsights(ctx context.Context, accountID string, from, to time.Time, series bool) (AccountInsights, error) {
	q := url.Values{
		"accountId": {accountID},
		"metrics":   {strings.Join(PinterestInsightMetrics, ",")},
		"fromDate":  {from.Format(time.DateOnly)},
		"toDate":    {to.Format(time.DateOnly)},
	}
	if series {
		q.Set("metricType", "time_series")
	}
	raw, err := c.getAddonGated(ctx, "/analytics/pinterest/account-insights", q)
	if err != nil {
		return AccountInsights{}, err
	}
	var out AccountInsights
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return AccountInsights{}, fmt.Errorf("zernio: decode pinterest account insights: %w", err)
		}
	}
	return out, nil
}
