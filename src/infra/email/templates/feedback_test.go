package templates

import (
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestRenderFeedbackStatus(t *testing.T) {
	tmpl := defaultByKey(t, KeyFeedbackStatus)
	one := &models.FeedbackEmailView{Items: []models.FeedbackEmailItem{{
		DisplayID: "FB-1042", Title: "Calendar <crashes>", Label: "Fixed",
		Message: "Shipped in 1.4.\nThanks!", MessageAuthor: "Serhii · Ogen team", URL: "https://app.example/feedback/f1",
	}}}
	r, err := Render(tmpl, Data{Name: "Ann", Feedback: one})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if r.Subject != "Fixed: Calendar <crashes>" {
		t.Errorf("subject = %q", r.Subject)
	}
	for _, body := range []string{r.HTML, r.Text} {
		for _, want := range []string{"Hi Ann", "FB-1042", "Fixed", "Shipped in 1.4.", "Serhii · Ogen team", "https://app.example/feedback/f1"} {
			if !strings.Contains(body, want) {
				t.Errorf("body missing %q", want)
			}
		}
	}
	if !strings.Contains(r.HTML, "Calendar &lt;crashes&gt;") {
		t.Error("title is not HTML-escaped")
	}

	several := &models.FeedbackEmailView{Items: []models.FeedbackEmailItem{
		{DisplayID: "FB-1", Title: "Export", Label: "Not planned", Reason: "Works as intended", URL: "u1"},
		{DisplayID: "FB-2", Title: "Dark mode", Label: "Shipped", URL: "u2"},
	}}
	r, err = Render(tmpl, Data{Name: "Ann", Feedback: several})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if r.Subject != "Updates on 2 of your reports" {
		t.Errorf("subject = %q", r.Subject)
	}
	for _, want := range []string{"Not planned: Works as intended", "FB-2", "Dark mode", "Shipped"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("text missing %q", want)
		}
	}
}

func TestRenderFeedbackReply(t *testing.T) {
	tmpl := defaultByKey(t, KeyFeedbackReply)
	r, err := Render(tmpl, Data{Name: "Ann", Feedback: &models.FeedbackEmailView{Items: []models.FeedbackEmailItem{{
		DisplayID: "FB-9", Title: "Export fails", Label: "Under review",
		Message: "Which browser?", MessageAuthor: "Serhii · Ogen team", URL: "https://app.example/feedback/f9",
	}}}})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if r.Subject != "The Ogen team replied: Export fails" {
		t.Errorf("subject = %q", r.Subject)
	}
	for _, body := range []string{r.HTML, r.Text} {
		for _, want := range []string{"FB-9", "Under review", "Which browser?", "Serhii · Ogen team", "https://app.example/feedback/f9"} {
			if !strings.Contains(body, want) {
				t.Errorf("body missing %q", want)
			}
		}
	}
}
