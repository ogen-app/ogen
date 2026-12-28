package clone

import (
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

func pinTarget() target {
	return target{platformID: "pin", postType: "image-post", platform: &models.Platform{
		ID: "pin", Name: "Pinterest",
		TextConstraints: models.TextConstraints{MaxTitleChars: 30, RequiresTitle: true, DestinationLink: true},
	}}
}

func TestCloneTitle(t *testing.T) {
	src := &models.Post{PlatformID: "li", Title: "Easy lemon pasta for busy weeknight dinners"}
	li := target{platformID: "x", platform: &models.Platform{ID: "x", Name: "X"}}

	if got := cloneTitle(src, li, Options{}); got != src.Title+" (X)" {
		t.Errorf("internal title: %q", got)
	}
	got := cloneTitle(src, pinTarget(), Options{})
	if strings.Contains(got, "(Pinterest)") || len([]rune(got)) > 30 || !strings.HasPrefix(src.Title, got) {
		t.Errorf("published title: %q", got)
	}
	if got != "Easy lemon pasta for busy" {
		t.Errorf("cut at a word: %q", got)
	}
	// A linked copy keeps the title; a pin still cuts it.
	if got := cloneTitle(src, li, Options{Link: true}); got != src.Title {
		t.Errorf("linked title: %q", got)
	}
	if got := cloneTitle(src, pinTarget(), Options{Link: true}); got != "Easy lemon pasta for busy" {
		t.Errorf("linked pin title: %q", got)
	}
	override := "Mine"
	if got := cloneTitle(src, pinTarget(), Options{TitleOverride: &override}); got != "Mine" {
		t.Errorf("override: %q", got)
	}
}

func TestCloneToPinterestTakesTheCampaignLink(t *testing.T) {
	src := &models.Post{ID: "s", PlatformID: "li", Title: "T", Content: "c", Status: models.PostStatusDraft,
		Campaign: &models.Campaign{TargetPlatforms: models.CampaignPlatforms{
			{ID: "pin", Options: &models.CampaignPlatformOptions{DefaultLink: "https://ogen.app/spring"}},
		}}}
	clone := buildClone(src, pinTarget(), Options{CopyCTA: true}, "n", "c", 0, time.Now())
	if clone.CTAUrl != "https://ogen.app/spring" {
		t.Errorf("link: %q", clone.CTAUrl)
	}

	src.CTAUrl = "https://ogen.app/own"
	if clone := buildClone(src, pinTarget(), Options{CopyCTA: true}, "n", "c", 0, time.Now()); clone.CTAUrl != "https://ogen.app/own" {
		t.Errorf("the source's link wins: %q", clone.CTAUrl)
	}
}

func TestCloneKeepsAPinsOptionsOnTheSamePlatform(t *testing.T) {
	src := &models.Post{ID: "s", PlatformID: "pin", Title: "T", Status: models.PostStatusDraft,
		PlatformOptions: &models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: "b1", CoverKeyFrameMS: new(1200)}}}
	clone := buildClone(src, pinTarget(), Options{}, "n", "c", 0, time.Now())
	if clone.PlatformOptions.PinterestBoardID() != "b1" {
		t.Fatalf("board: %+v", clone.PlatformOptions.Pinterest)
	}
	*clone.PlatformOptions.Pinterest.CoverKeyFrameMS = 5
	if *src.PlatformOptions.Pinterest.CoverKeyFrameMS != 1200 {
		t.Error("the copy shares the source's cover frame")
	}
}
