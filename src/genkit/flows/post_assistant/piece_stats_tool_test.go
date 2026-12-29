package post_assistant

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

// On a post in a set, the figures are the set's, with the posts not out yet;
// the analytics body is passed through as it is.
func TestGetPieceStats_Set(t *testing.T) {
	f := newSetFixture()
	f.post("o", "pLI", "li1", models.PostStatusPublished, "The launch.")
	f.post("a", "pX", "x1", models.PostStatusScheduled, "Launch on X.")
	f.link("o", "a")
	out, err := toolGetPieceStats(f.ctx(t, "a"), struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if out.PieceID == nil || *out.PieceID != "pc1" || f.stats.pieceID != "pc1" || f.stats.postID != "" {
		t.Fatalf("read %+v; stats asked for set %q, post %q", out, f.stats.pieceID, f.stats.postID)
	}
	if len(out.NotOut) != 1 || out.NotOut[0] != (NotOutPost{PostID: "a", PlatformID: "pX", Status: "scheduled"}) {
		t.Errorf("not out = %+v", out.NotOut)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"data":{"piece_id":"pc1"`) {
		t.Errorf("the analytics body isn't passed through as it is: %s", b)
	}
}

// A post on one platform gets its own figures in the same shape.
func TestGetPieceStats_PostAlone(t *testing.T) {
	f := newSetFixture()
	f.post("solo", "pLI", "li1", models.PostStatusPublished, "Alone.")
	out, err := toolGetPieceStats(f.ctx(t, "solo"), struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if out.PieceID != nil || out.Data == nil || f.stats.postID != "solo" || len(out.NotOut) != 0 {
		t.Fatalf("read %+v; stats asked for post %q", out, f.stats.postID)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"pieceId":null`) {
		t.Errorf("pieceId isn't null: %s", b)
	}
}

// No figures yet: the reason comes back with no data.
func TestGetPieceStats_NoData(t *testing.T) {
	f := newSetFixture()
	f.stats.reason = "no_data"
	f.post("o", "pLI", "li1", models.PostStatusDraft, "The launch.")
	f.post("a", "pX", "x1", models.PostStatusDraft, "Launch on X.")
	f.link("o", "a")
	out, err := toolGetPieceStats(f.ctx(t, "o"), struct{}{})
	if err != nil || out.Data != nil || out.Reason != "no_data" || len(out.NotOut) != 2 {
		t.Fatalf("read %+v, %v", out, err)
	}
}
