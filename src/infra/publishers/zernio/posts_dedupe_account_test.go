package zernio

import (
	"net/http"
	"testing"
	"time"
)

func TestFindByContentForMatchesTheAccount(t *testing.T) {
	s := newStub()
	defer s.Close()
	s.handle("GET", "/posts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, listEnvelope{Posts: []Job{
			{ID: "other-account", Content: "", Platforms: []PlatformOutcome{{Platform: "pinterest", AccountID: "acc-2"}}},
			{ID: "mine", Content: "", Platforms: []PlatformOutcome{{Platform: "pinterest", AccountID: "acc-1"}}},
		}})
	})
	c := newClient(s)
	job, err := c.FindByContentFor(t.Context(), "", "acc-1", time.Hour)
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if job == nil || job.ID != "mine" {
		t.Errorf("want the acc-1 job, got %+v", job)
	}
	if job, _ := c.FindByContentFor(t.Context(), "", "acc-3", time.Hour); job != nil {
		t.Errorf("no job for acc-3, got %+v", job)
	}
}
