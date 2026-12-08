package zernio

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestGetPinterestAccountInsights(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	var q map[string]string
	stub.handle("GET", "/analytics/pinterest/account-insights", func(w http.ResponseWriter, r *http.Request) {
		q = map[string]string{}
		for k := range r.URL.Query() {
			q[k] = r.URL.Query().Get(k)
		}
		jsonResponse(http.StatusOK, map[string]any{
			"accountId": "pin-1",
			"dateRange": map[string]string{"since": "2026-11-08", "until": "2026-12-06"},
			"metrics": map[string]any{
				"outbound_clicks": map[string]any{"total": 2840, "values": []map[string]any{{"date": "2026-12-06", "value": 120}}},
				"follower_count":  map[string]any{"total": 3412},
			},
			"unavailableMetrics": []string{"saves"},
		})(w, r)
	})
	from := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	got, err := newTestClient(stub).GetPinterestAccountInsights(t.Context(), "pin-1", from, from.AddDate(0, 0, 30), true)
	if err != nil {
		t.Fatalf("insights: %v", err)
	}
	if q["accountId"] != "pin-1" || q["fromDate"] != "2026-11-08" || q["toDate"] != "2026-12-08" || q["metricType"] != "time_series" {
		t.Errorf("query: %v", q)
	}
	if got.Metrics["outbound_clicks"].Total != 2840 || len(got.Metrics["outbound_clicks"].Values) != 1 || got.Unavailable[0] != "saves" {
		t.Errorf("decoded: %+v", got)
	}
}

func TestGetPinterestAccountInsightsWithoutTheAddon(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	stub.handle("GET", "/analytics/pinterest/account-insights", jsonResponse(http.StatusPaymentRequired, map[string]any{"error": "Analytics add-on required", "requiresAddon": true}))
	_, err := newTestClient(stub).GetPinterestAccountInsights(t.Context(), "pin-1", time.Now(), time.Now(), false)
	if !errors.Is(err, ErrAnalyticsUnavailable) {
		t.Errorf("err = %v, want ErrAnalyticsUnavailable", err)
	}
}
