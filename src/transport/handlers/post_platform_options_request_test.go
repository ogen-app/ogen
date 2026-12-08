package handlers

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestPostRequestPinterestOptions(t *testing.T) {
	stored := func() *models.Post {
		return &models.Post{SocialAccountID: "acc-1", PlatformID: "pin", PlatformOptions: &models.PlatformOptions{
			Pinterest: &models.PinterestOptions{BoardID: "b1", BoardName: "Recipes", IsAIGenerated: true},
		}}
	}

	// Omitted options are kept while the account and platform stay.
	keep := postRequest{SocialAccountID: "acc-1", PlatformID: "pin"}
	p := stored()
	keep.apply(p, models.PostStatusDraft)
	if p.PlatformOptions.PinterestBoardID() != "b1" {
		t.Errorf("omitted options changed: %+v", p.PlatformOptions)
	}
	if keep.mutatesLockedContent(stored()) {
		t.Error("omitting the options must not count as a content change")
	}

	// A new account drops the board but keeps the rest, without touching the
	// stored post's options, and that is a change to submitted content.
	moved := postRequest{SocialAccountID: "acc-2", PlatformID: "pin"}
	before := stored()
	next := moved.platformOptions(before)
	if next.PinterestBoardID() != "" || !next.Pinterest.IsAIGenerated {
		t.Errorf("after an account switch: %+v", next.Pinterest)
	}
	if before.PlatformOptions.PinterestBoardID() != "b1" {
		t.Error("platformOptions changed the stored post")
	}
	if !moved.mutatesLockedContent(stored()) {
		t.Error("dropping a submitted pin's board is a content change")
	}

	// A new platform drops the old platform's options.
	switched := postRequest{SocialAccountID: "acc-1", PlatformID: "li"}
	if got := switched.platformOptions(stored()); got != nil {
		t.Errorf("options kept across a platform switch: %+v", got)
	}

	// Sent options win, also with a new account; null clears them.
	set := postRequest{SocialAccountID: "acc-2", PlatformID: "pin",
		PlatformOptions: present(models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: "b9"}})}
	if got := set.platformOptions(stored()).PinterestBoardID(); got != "b9" {
		t.Errorf("sent board: %q", got)
	}
	cleared := postRequest{SocialAccountID: "acc-1", PlatformID: "pin", PlatformOptions: Optional[models.PlatformOptions]{Present: true}}
	if cleared.platformOptions(stored()) != nil {
		t.Error("null should clear the options")
	}
}
