package queues_test

import (
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/jobs/queues"
)

// lookupStub serves GET /analytics: a list request (no postId) gets page,
// a single-post lookup gets lookup(postId). Lookups are recorded in order.
type lookupStub struct {
	mu      sync.Mutex
	lookups []string
}

func (s *lookupStub) handler(t *testing.T, page []any, lookup func(w http.ResponseWriter, postID string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("profileId") != "prof-1" {
			t.Errorf("profileId: got %q want prof-1", q.Get("profileId"))
		}
		postID := q.Get("postId")
		if postID == "" {
			if q.Get("source") != "late" {
				t.Errorf("list source: got %q want late", q.Get("source"))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"analytics":  page,
				"pagination": map[string]any{"page": 1, "limit": 100, "total": len(page), "pages": 1},
			})
			return
		}
		s.mu.Lock()
		s.lookups = append(s.lookups, postID)
		s.mu.Unlock()
		lookup(w, postID)
	}
}

func (s *lookupStub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lookups)
}

// externalItem is the single-post answer for a post published outside Zernio:
// its postId is Zernio's external id, not the platform id it was asked for.
func externalItem(platformPostID string, impressions int) map[string]any {
	return map[string]any{
		"postId": "ext-" + platformPostID, "latePostId": nil, "isExternal": true, "syncStatus": "synced",
		"analytics": map[string]any{"impressions": impressions},
		"platformAnalytics": []any{map[string]any{
			"platform": "instagram", "platformPostId": platformPostID,
			"analytics": map[string]any{"impressions": impressions},
		}},
	}
}

// seedVerifiedPost seeds a post confirmed with verify-external: its
// publisher_post_id is the platform's own id, and it carries the first reading
// verify-external recorded, checked checkedAgo before now.
func seedVerifiedPost(postRepo *fakePostRepo, analyticsRepo *fakeAnalyticsRepo, id, platformPostID string, checkedAgo time.Duration) {
	seedPublishedPost(postRepo, id, platformPostID, "t1")
	at := time.Now().UTC().Add(-checkedAgo)
	analyticsRepo.upserted[id] = &models.PostAnalytics{
		PostID: id, PublisherPostID: platformPostID, Publisher: models.PublisherZernio,
		Impressions: 1, FirstSeenAt: at, LastChangedAt: at, LastCheckedAt: at,
	}
}

func newLookupFixture() (*fakePostRepo, *fakeAnalyticsRepo, *fakeSettings) {
	settings := newFakeSettings()
	seedProfile(settings, "t1", "prof-1")
	return newFakePostRepo(), newFakeAnalyticsRepo(), settings
}

func TestRefreshLooksUpVerifiedPostByPlatformID(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	ls := &lookupStub{}
	stub.handle("GET", "/analytics", ls.handler(t,
		[]any{map[string]any{"postId": "z-1", "analytics": map[string]any{"impressions": 10}}},
		func(w http.ResponseWriter, postID string) { writeJSON(w, http.StatusOK, externalItem(postID, 500)) },
	))

	postRepo, analyticsRepo, settings := newLookupFixture()
	seedPublishedPost(postRepo, "post-1", "z-1", "t1")
	seedVerifiedPost(postRepo, analyticsRepo, "post-v", "17999", 2*time.Hour)

	proc := newRefreshProcessor(stub, postRepo, analyticsRepo, settings)
	if err := proc.Process(t.Context(), queues.RefreshZernioAnalyticsTask{}); err != nil {
		t.Fatalf("process: %v", err)
	}

	// The late post comes from the page and isn't looked up again.
	if got := ls.seen(); !slices.Equal(got, []string{"17999"}) {
		t.Fatalf("lookups: got %v want [17999]", got)
	}
	got := analyticsRepo.upserted["post-v"]
	if got == nil || got.Impressions != 500 {
		t.Fatalf("verified post not refreshed: %+v", got)
	}
	// The stored key stays the post's publisher_post_id, not Zernio's external id.
	if got.PublisherPostID != "17999" {
		t.Errorf("publisher_post_id: got %q want 17999", got.PublisherPostID)
	}
	if analyticsRepo.snapshots != 2 {
		t.Errorf("history points: got %d want 2 (late post + verified post)", analyticsRepo.snapshots)
	}
	if analyticsRepo.upserted["post-1"].Impressions != 10 {
		t.Errorf("late post: %+v", analyticsRepo.upserted["post-1"])
	}
	if v, _, _ := settings.Get(tctx("t1"), zernio.SettingAnalyticsLastRefreshStatus); v != zernio.SyncStatusOK {
		t.Errorf("refresh status: got %q want ok", v)
	}
}

// A verified post checked within its decay interval, and a post with no
// figures yet, aren't looked up.
func TestRefreshLookupOnlyForDuePostsWithFigures(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	ls := &lookupStub{}
	stub.handle("GET", "/analytics", ls.handler(t, nil,
		func(w http.ResponseWriter, postID string) { writeJSON(w, http.StatusOK, externalItem(postID, 7)) },
	))

	postRepo, analyticsRepo, settings := newLookupFixture()
	seedVerifiedPost(postRepo, analyticsRepo, "post-recent", "recent", 5*time.Minute)
	seedPublishedPost(postRepo, "post-never", "never", "t1")

	proc := newRefreshProcessor(stub, postRepo, analyticsRepo, settings)
	if err := proc.Process(t.Context(), queues.RefreshZernioAnalyticsTask{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if got := ls.seen(); len(got) != 0 {
		t.Fatalf("lookups: got %v want none", got)
	}
}

// A lookup still syncing, and one Zernio has no figures for, keep their figures
// and are marked checked; neither fails the tenant or stops the others.
func TestRefreshLookupPendingAndNoFigures(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	ls := &lookupStub{}
	stub.handle("GET", "/analytics", ls.handler(t, nil, func(w http.ResponseWriter, postID string) {
		switch postID {
		case "pending":
			writeJSON(w, http.StatusAccepted, map[string]any{"postId": postID, "syncStatus": "pending", "analytics": map[string]any{}})
		case "failed":
			writeJSON(w, http.StatusFailedDependency, map[string]any{"postId": postID, "syncStatus": "failed"})
		default:
			writeJSON(w, http.StatusOK, externalItem(postID, 42))
		}
	}))

	postRepo, analyticsRepo, settings := newLookupFixture()
	// Checked longest ago first, so the order is fixed: pending, failed, ok.
	seedVerifiedPost(postRepo, analyticsRepo, "post-pending", "pending", 4*time.Hour)
	seedVerifiedPost(postRepo, analyticsRepo, "post-failed", "failed", 3*time.Hour)
	seedVerifiedPost(postRepo, analyticsRepo, "post-ok", "ok", 2*time.Hour)
	pendingChecked := analyticsRepo.upserted["post-pending"].LastCheckedAt
	failedChecked := analyticsRepo.upserted["post-failed"].LastCheckedAt

	proc := newRefreshProcessor(stub, postRepo, analyticsRepo, settings)
	if err := proc.Process(t.Context(), queues.RefreshZernioAnalyticsTask{}); err != nil {
		t.Fatalf("process: %v", err)
	}

	if got := ls.seen(); !slices.Equal(got, []string{"pending", "failed", "ok"}) {
		t.Fatalf("lookups: got %v want [pending failed ok]", got)
	}
	if got := analyticsRepo.upserted["post-pending"]; !got.LastCheckedAt.After(pendingChecked) || got.Impressions != 1 {
		t.Errorf("pending post should be marked checked with its figures kept: %+v", got)
	}
	if got := analyticsRepo.upserted["post-failed"]; !got.LastCheckedAt.After(failedChecked) || got.Impressions != 1 {
		t.Errorf("failed post should be marked checked with its figures kept: %+v", got)
	}
	if got := analyticsRepo.upserted["post-ok"]; got.Impressions != 42 {
		t.Errorf("ok post not refreshed: %+v", got)
	}
	if v, _, _ := settings.Get(tctx("t1"), zernio.SettingAnalyticsLastRefreshStatus); v != zernio.SyncStatusOK {
		t.Errorf("refresh status: got %q want ok", v)
	}
}

// A rate limit on a lookup ends the tenant's sweep and is recorded, like a
// failed page.
func TestRefreshLookupRateLimitEndsSweep(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	ls := &lookupStub{}
	stub.handle("GET", "/analytics", ls.handler(t, nil, func(w http.ResponseWriter, _ string) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "slow down"})
	}))

	postRepo, analyticsRepo, settings := newLookupFixture()
	seedVerifiedPost(postRepo, analyticsRepo, "post-a", "a", 3*time.Hour)
	seedVerifiedPost(postRepo, analyticsRepo, "post-b", "b", 2*time.Hour)

	proc := newRefreshProcessor(stub, postRepo, analyticsRepo, settings)
	if err := proc.Process(t.Context(), queues.RefreshZernioAnalyticsTask{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if got := ls.seen(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("lookups: got %v want [a] (sweep ends on the rate limit)", got)
	}
	if v, _, _ := settings.Get(tctx("t1"), zernio.SettingAnalyticsLastRefreshStatus); v == zernio.SyncStatusOK || v == "" {
		t.Errorf("status should record the error, got %q", v)
	}
}

// Posts that keep answering "still syncing" don't take every lookup slot: the
// next tick reaches the post the cap left out.
func TestRefreshLookupPendingDoesNotStarveOthers(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	ls := &lookupStub{}
	stub.handle("GET", "/analytics", ls.handler(t, nil, func(w http.ResponseWriter, postID string) {
		writeJSON(w, http.StatusAccepted, map[string]any{"postId": postID, "syncStatus": "pending", "analytics": map[string]any{}})
	}))

	postRepo, analyticsRepo, settings := newLookupFixture()
	const n = 26
	for i := range n {
		seedVerifiedPost(postRepo, analyticsRepo, fmt.Sprintf("post-%02d", i), fmt.Sprintf("p%02d", i), time.Duration(2*n-i)*time.Hour)
	}

	proc := newRefreshProcessor(stub, postRepo, analyticsRepo, settings)
	for i := range 2 {
		if err := proc.Process(t.Context(), queues.RefreshZernioAnalyticsTask{}); err != nil {
			t.Fatalf("process tick %d: %v", i, err)
		}
	}
	got := ls.seen()
	if len(got) != n || got[n-1] != "p25" {
		t.Fatalf("lookups over two ticks: got %v, want p00..p24 then p25", got)
	}
}

// At most 25 posts are looked up per tick, least recently checked first.
func TestRefreshLookupCapPerTick(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	ls := &lookupStub{}
	stub.handle("GET", "/analytics", ls.handler(t, nil,
		func(w http.ResponseWriter, postID string) { writeJSON(w, http.StatusOK, externalItem(postID, 3)) },
	))

	postRepo, analyticsRepo, settings := newLookupFixture()
	const n = 30
	for i := range n {
		// p00 was checked longest ago.
		seedVerifiedPost(postRepo, analyticsRepo, fmt.Sprintf("post-%02d", i), fmt.Sprintf("p%02d", i), time.Duration(2*n-i)*time.Hour)
	}

	proc := newRefreshProcessor(stub, postRepo, analyticsRepo, settings)
	if err := proc.Process(t.Context(), queues.RefreshZernioAnalyticsTask{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	got := ls.seen()
	if len(got) != 25 {
		t.Fatalf("lookups: got %d want 25", len(got))
	}
	if got[0] != "p00" || got[24] != "p24" {
		t.Errorf("lookup order: got %v, want p00..p24", got)
	}
}
