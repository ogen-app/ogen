package piece_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/piece/piecetest"
)

func TestSuggestions(t *testing.T) {
	f := piecetest.New(t)
	me := f.Post(t, piecetest.Opts{Title: "Spring **pricing** update", Content: "We are changing our pricing plans for every team this spring. More below.", Scheduled: piecetest.At(10, 9)})
	sibling := f.Post(t, piecetest.Opts{Title: "Unrelated"})
	f.Link(t, me.ID, sibling.ID)

	idea := f.Post(t, piecetest.Opts{Title: "Nothing alike", Content: "Nothing alike at all here"})
	sameTitle := f.Post(t, piecetest.Opts{Title: "Spring pricing update (LinkedIn)", Content: "Other words entirely", Scheduled: piecetest.At(20, 9)})
	sameTitleNear := f.Post(t, piecetest.Opts{Title: "spring  pricing UPDATE", Content: "Other words entirely", Scheduled: piecetest.At(11, 9)})
	// Title words {spring, pricing, update, team} vs {spring, pricing, update}: 0.75.
	similarTitle := f.Post(t, piecetest.Opts{Title: "Spring pricing update for the team", Content: "Nothing in common"})
	// {spring, pricing, news, today, team} vs {spring, pricing, update}: 2/6, too far.
	farTitle := f.Post(t, piecetest.Opts{Title: "Spring pricing news today team", Content: "Nothing in common"})
	opening := f.Post(t, piecetest.Opts{Title: "Different", Content: "We are changing pricing plans for every team! Then more."})
	elsewhere := f.Post(t, piecetest.Opts{Title: "Spring pricing update", Content: "x"})
	elsewhereSib := f.Post(t, piecetest.Opts{})
	f.Link(t, elsewhereSib.ID, elsewhere.ID)
	otherCampaign := f.Post(t, piecetest.Opts{Campaign: "c2", Title: "Spring pricing update"})
	theirs := f.Post(t, piecetest.Opts{Campaign: "c-other", Tenant: piecetest.OtherTenant, Title: "Spring pricing update"})
	_, _, _ = otherCampaign, theirs, farTitle
	for _, q := range []string{
		`INSERT INTO ideas (id, tenant_id, title, created_by_name) VALUES ('idea-1', 'default', 'I', 'Owner')`,
		fmt.Sprintf(`INSERT INTO post_ideas (post_id, idea_id, tenant_id) VALUES ('%s', 'idea-1', 'default'), ('%s', 'idea-1', 'default')`, me.ID, idea.ID),
	} {
		if _, err := f.DB.ExecContext(f.Ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	got, err := f.Svc.Suggestions(f.Ctx, me.ID)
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

	if _, err := f.Svc.Suggestions(f.Ctx, "gone"); !errors.Is(err, piece.ErrPostNotFound) {
		t.Errorf("missing post = %v", err)
	}
}

// The 500 newest posts are compared; an older match is not found.
func TestSuggestionsScanTheNewest500(t *testing.T) {
	f := piecetest.New(t)
	me := f.Post(t, piecetest.Opts{Title: "Launch day"})
	oldest := f.Post(t, piecetest.Opts{Title: "Launch day"})
	newer := make([]*models.Post, 500)
	for i := range newer {
		p := *oldest
		p.ID = fmt.Sprintf("newer-%03d", i)
		p.Title = "Unrelated " + p.ID
		p.Content = "Nothing"
		p.CreatedAt = oldest.CreatedAt.Add(time.Duration(i+1) * time.Second)
		newer[i] = &p
	}
	if err := f.Posts.CreateBatch(f.Ctx, newer); err != nil {
		t.Fatal(err)
	}
	got, err := f.Svc.Suggestions(f.Ctx, me.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("suggestions = %+v, %v; want none (the match is past the scan)", got, err)
	}
}

// Ten at most, best first.
func TestSuggestionsAreCapped(t *testing.T) {
	f := piecetest.New(t)
	me := f.Post(t, piecetest.Opts{Title: "Launch day"})
	for range 12 {
		f.Post(t, piecetest.Opts{Title: "Launch day"})
	}
	got, err := f.Svc.Suggestions(f.Ctx, me.ID)
	if err != nil || len(got) != 10 {
		t.Fatalf("suggestions = %d, %v; want 10", len(got), err)
	}
}
