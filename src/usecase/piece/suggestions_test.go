package piece_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/piece"
)

func TestSuggestions(t *testing.T) {
	f := newFixture(t)
	me := f.post(t, postOpts{title: "Spring **pricing** update", content: "We are changing our pricing plans for every team this spring. More below.", scheduled: at(10, 9)})
	sibling := f.post(t, postOpts{title: "Unrelated"})
	f.link(t, me.ID, sibling.ID)

	idea := f.post(t, postOpts{title: "Nothing alike", content: "Nothing alike at all here"})
	sameTitle := f.post(t, postOpts{title: "Spring pricing update (LinkedIn)", content: "Other words entirely", scheduled: at(20, 9)})
	sameTitleNear := f.post(t, postOpts{title: "spring  pricing UPDATE", content: "Other words entirely", scheduled: at(11, 9)})
	// Title words {spring, pricing, update, team} vs {spring, pricing, update}: 0.75.
	similarTitle := f.post(t, postOpts{title: "Spring pricing update for the team", content: "Nothing in common"})
	// {spring, pricing, news, today, team} vs {spring, pricing, update}: 2/6, too far.
	farTitle := f.post(t, postOpts{title: "Spring pricing news today team", content: "Nothing in common"})
	opening := f.post(t, postOpts{title: "Different", content: "We are changing pricing plans for every team! Then more."})
	elsewhere := f.post(t, postOpts{title: "Spring pricing update", content: "x"})
	elsewhereSib := f.post(t, postOpts{})
	f.link(t, elsewhereSib.ID, elsewhere.ID)
	otherCampaign := f.post(t, postOpts{campaign: "c2", title: "Spring pricing update"})
	theirs := f.post(t, postOpts{campaign: "c-other", tenant: otherTenant, title: "Spring pricing update"})
	_, _, _ = otherCampaign, theirs, farTitle
	for _, q := range []string{
		`INSERT INTO ideas (id, tenant_id, title, created_by_name) VALUES ('idea-1', 'default', 'I', 'Owner')`,
		fmt.Sprintf(`INSERT INTO post_ideas (post_id, idea_id, tenant_id) VALUES ('%s', 'idea-1', 'default'), ('%s', 'idea-1', 'default')`, me.ID, idea.ID),
	} {
		if _, err := f.db.ExecContext(f.ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	got, err := f.svc.Suggestions(f.ctx, me.ID)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		id      string
		reasons []string
		other   bool
	}
	want := []row{
		{idea.ID, []string{piece.ReasonSameIdea}, false},
		// Same title: the dated one closer to me first, then the one in
		// another set.
		{sameTitleNear.ID, []string{piece.ReasonSameTitle}, false},
		{sameTitle.ID, []string{piece.ReasonSameTitle}, false},
		{elsewhere.ID, []string{piece.ReasonSameTitle}, true},
		{similarTitle.ID, []string{piece.ReasonSimilarTitle}, false},
		{opening.ID, []string{piece.ReasonSimilarOpening}, false},
	}
	var rows []row
	for _, s := range got {
		rows = append(rows, row{s.PostID, s.Reasons, s.InOtherPiece})
	}
	if !slices.EqualFunc(rows, want, func(a, b row) bool {
		return a.id == b.id && a.other == b.other && slices.Equal(a.reasons, b.reasons)
	}) {
		t.Fatalf("suggestions = %+v\nwant %+v", rows, want)
	}

	if _, err := f.svc.Suggestions(f.ctx, "gone"); !errors.Is(err, piece.ErrPostNotFound) {
		t.Errorf("missing post = %v", err)
	}
}

// The 500 newest posts are compared; an older match is not found.
func TestSuggestionsScanTheNewest500(t *testing.T) {
	f := newFixture(t)
	me := f.post(t, postOpts{title: "Launch day"})
	oldest := f.post(t, postOpts{title: "Launch day"})
	newer := make([]*models.Post, 500)
	for i := range newer {
		p := *oldest
		p.ID = fmt.Sprintf("newer-%03d", i)
		p.Title = "Unrelated " + p.ID
		p.Content = "Nothing"
		p.CreatedAt = oldest.CreatedAt.Add(time.Duration(i+1) * time.Second)
		newer[i] = &p
	}
	if err := f.posts.CreateBatch(f.ctx, newer); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.Suggestions(f.ctx, me.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("suggestions = %+v, %v; want none (the match is past the scan)", got, err)
	}
}

// Ten at most, best first.
func TestSuggestionsAreCapped(t *testing.T) {
	f := newFixture(t)
	me := f.post(t, postOpts{title: "Launch day"})
	for range 12 {
		f.post(t, postOpts{title: "Launch day"})
	}
	got, err := f.svc.Suggestions(f.ctx, me.ID)
	if err != nil || len(got) != 10 {
		t.Fatalf("suggestions = %d, %v; want 10", len(got), err)
	}
}
