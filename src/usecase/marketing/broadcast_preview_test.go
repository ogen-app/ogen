package marketing

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
)

type savedBroadcast struct {
	repository.EmailBroadcastRepository
	b models.EmailBroadcast
}

func (s *savedBroadcast) Get(_ context.Context, id string) (*models.EmailBroadcast, error) {
	if id != s.b.ID {
		return nil, sql.ErrNoRows
	}
	cp := s.b
	return &cp, nil
}

// TestPreviewOverrides previews unsaved edits: a present override replaces
// the saved field even when it is empty, and an absent one keeps it.
func TestPreviewOverrides(t *testing.T) {
	svc := NewBroadcasts(BroadcastsDeps{
		Repo: &savedBroadcast{b: models.EmailBroadcast{
			ID: "b1", Name: "News", Subject: "Saved subject", PreviewText: "Saved preheader", Topic: "product_updates",
			Content: json.RawMessage(`[{"id":"p","type":"paragraph","content":[{"type":"text","text":"Saved body"}]}]`),
		}},
		Mail: queues.EmailDeps{
			LinkBaseURL: "https://api.ogen.test",
			LinkSecret:  func(context.Context) (string, error) { return "secret", nil },
		},
	})

	kept, err := svc.Preview(t.Context(), PreviewInput{ID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	if kept.Subject != "Saved subject" || !strings.Contains(kept.HTML, "Saved preheader") || !strings.Contains(kept.Text, "Saved body") {
		t.Errorf("no overrides didn't keep the saved fields: %q", kept.Subject)
	}

	cleared, err := svc.Preview(t.Context(), PreviewInput{
		ID: "b1", Subject: new(""), PreviewText: new(""), ContentJSON: new(`[{"id":"q","type":"paragraph","content":[{"type":"text","text":"Edited body"}]}]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Subject != "" || strings.Contains(cleared.HTML, "Saved preheader") {
		t.Errorf("cleared overrides kept the saved subject %q or preheader", cleared.Subject)
	}
	if strings.Contains(cleared.Text, "Saved body") || !strings.Contains(cleared.Text, "Edited body") {
		t.Errorf("the content override wasn't used:\n%s", cleared.Text)
	}
}
