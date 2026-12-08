package queues_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
)

const pinterestSqid = "Pn4vK8mWz1Bc"

// fakeBoardRepo serves a fixed board list per account.
type fakeBoardRepo struct {
	boards map[string][]models.SocialAccountBoard
}

func (r *fakeBoardRepo) List(_ context.Context, accountID string) ([]models.SocialAccountBoard, error) {
	return r.boards[accountID], nil
}
func (r *fakeBoardRepo) Get(_ context.Context, accountID, boardID string) (*models.SocialAccountBoard, error) {
	for _, b := range r.boards[accountID] {
		if b.BoardID == boardID {
			return &b, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (r *fakeBoardRepo) Replace(context.Context, string, []models.SocialAccountBoard, time.Time) error {
	return nil
}
func (r *fakeBoardRepo) Upsert(context.Context, models.SocialAccountBoard) error { return nil }
func (r *fakeBoardRepo) SetDefault(context.Context, string, string) (bool, error) {
	return false, nil
}
func (r *fakeBoardRepo) TouchUsed(context.Context, string, string, time.Time) error { return nil }
func (r *fakeBoardRepo) WithAccountLock(ctx context.Context, _ string, fn func(context.Context, repository.SocialAccountBoardRepository) error) error {
	return fn(ctx, r)
}

// pinterestSubmit runs one pin through the submit worker and returns what was
// sent to Zernio (zero when nothing was) and the post afterwards.
func pinterestSubmit(t *testing.T, account models.SocialAccount, boards []models.SocialAccountBoard, edit func(*models.Post)) (zernio.SubmitRequest, *models.Post) {
	t.Helper()
	stub := newStubZernio()
	defer stub.Close()
	var sent zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-1", Status: zernio.JobStatusScheduled}})
	})
	// Zernio's board list is the stored one, so a board missing from it is gone.
	stub.handle("GET", "/accounts/"+account.ID+"/pinterest-boards", func(w http.ResponseWriter, r *http.Request) {
		var list []map[string]string
		for _, b := range boards {
			list = append(list, map[string]string{"id": b.BoardID, "name": b.Name})
		}
		writeJSON(w, http.StatusOK, map[string]any{"boards": list})
	})
	account.Platform = "pinterest"
	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{"p_test": {account}})
	deps.BoardRepo = &fakeBoardRepo{boards: map[string][]models.SocialAccountBoard{account.ID: boards}}

	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID:               "pin-1",
		CampaignID:       "camp-1",
		PlatformID:       pinterestSqid,
		PlatformPostType: "image-post",
		Title:            "Easy lemon pasta",
		Content:          "**Creamy** lemon pasta in 20 minutes.",
		CTAUrl:           "https://ogen.app/recipes/lemon-pasta",
		Status:           models.PostStatusScheduled,
		ScheduledAt:      &now,
		Campaign:         &models.Campaign{ID: "camp-1", Name: "Spring Recipes"},
		Platform: &models.Platform{ID: pinterestSqid, Name: "Pinterest", TextConstraints: models.TextConstraints{
			MaxContentChars: 800, MaxTitleChars: 100, RequiresTitle: true, DestinationLink: true,
		}},
	}
	if edit != nil {
		edit(post)
	}
	postRepo.put(post)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}
	got, _ := postRepo.GetByID(t.Context(), post.ID)
	return sent, got
}

func TestSubmitPinterestSendsBoardLinkCoverAndLabel(t *testing.T) {
	boards := []models.SocialAccountBoard{{BoardID: "b1", Name: "Recipes", IsDefault: true}, {BoardID: "b2", Name: "Weeknight dinners"}}
	sent, _ := pinterestSubmit(t, models.SocialAccount{ID: "pin-acc"}, boards, func(p *models.Post) {
		p.PlatformOptions = &models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: "b2", IsAIGenerated: true, CoverKeyFrameMS: new(4200)}}
	})
	if len(sent.Platforms) != 1 || sent.Platforms[0].PlatformSpecificData == nil {
		t.Fatalf("platforms: %+v", sent.Platforms)
	}
	data := sent.Platforms[0].PlatformSpecificData
	if data.BoardID != "b2" || data.Title != "Easy lemon pasta" || !data.IsAIGenerated {
		t.Errorf("platformSpecificData: %+v", data)
	}
	if data.CoverImageKeyFrameTime == nil || *data.CoverImageKeyFrameTime != 4 {
		t.Errorf("cover frame: %v", data.CoverImageKeyFrameTime)
	}
	want := "https://ogen.app/recipes/lemon-pasta?utm_campaign=spring-recipes&utm_medium=social&utm_source=pinterest"
	if data.Link != want {
		t.Errorf("link: got %q want %q", data.Link, want)
	}
	if sent.Content != "Creamy lemon pasta in 20 minutes." {
		t.Errorf("the description must not carry the link: %q", sent.Content)
	}
}

func TestSubmitPinterestUsesTheDefaultBoardAndAnUntaggedLink(t *testing.T) {
	off := false
	account := models.SocialAccount{ID: "pin-acc", Settings: models.SocialAccountSettings{TagLinks: &off}}
	boards := []models.SocialAccountBoard{{BoardID: "b1", Name: "Recipes", IsDefault: true}, {BoardID: "b2"}}
	sent, _ := pinterestSubmit(t, account, boards, nil)
	data := sent.Platforms[0].PlatformSpecificData
	if data.BoardID != "b1" {
		t.Errorf("board: got %q want the default b1", data.BoardID)
	}
	if data.Link != "https://ogen.app/recipes/lemon-pasta" {
		t.Errorf("link: %q", data.Link)
	}
}

func TestSubmitPinterestWithoutAUsableBoardFails(t *testing.T) {
	cases := []struct {
		name   string
		boards []models.SocialAccountBoard
		board  string
		reason string
	}{
		{"no board and no default", []models.SocialAccountBoard{{BoardID: "b1"}}, "", "board_required"},
		{"the named board is gone", []models.SocialAccountBoard{{BoardID: "b1", IsDefault: true}}, "b9", "board_missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent, got := pinterestSubmit(t, models.SocialAccount{ID: "pin-acc"}, tc.boards, func(p *models.Post) {
				if tc.board != "" {
					p.PlatformOptions = &models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: tc.board}}
				}
			})
			if len(sent.Platforms) != 0 {
				t.Errorf("nothing should reach Zernio, sent %+v", sent)
			}
			if got.Status != models.PostStatusFailed || !strings.HasPrefix(got.FailureReason, tc.reason+":") {
				t.Errorf("status %q reason %q, want failed %s", got.Status, got.FailureReason, tc.reason)
			}
		})
	}
}

// A board created on Pinterest after Ogen last listed the account's boards
// is found on Zernio, not called gone.
func TestSubmitPinterestLooksUpABoardMissingFromTheStoredList(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	var sent zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-1", Status: zernio.JobStatusScheduled}})
	})
	stub.handle("GET", "/accounts/pin-acc/pinterest-boards", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"boards": []map[string]string{{"id": "b1"}, {"id": "b-new"}}})
	})
	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{"p_test": {{ID: "pin-acc", Platform: "pinterest"}}})
	repo := &fakeBoardRepo{boards: map[string][]models.SocialAccountBoard{"pin-acc": {{BoardID: "b1", IsDefault: true}}}}
	deps.BoardRepo = &refreshingBoardRepo{fakeBoardRepo: repo}
	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID: "pin-new", PlatformID: pinterestSqid, PlatformPostType: "image-post", Title: "T", Content: "c",
		Status: models.PostStatusScheduled, ScheduledAt: &now,
		Platform:        &models.Platform{ID: pinterestSqid, Name: "Pinterest", TextConstraints: models.TextConstraints{MaxTitleChars: 100}},
		PlatformOptions: &models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: "b-new"}},
	}
	postRepo.put(post)
	if err := (&queues.SubmitPostProcessor{Deps: deps}).Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(sent.Platforms) == 0 || sent.Platforms[0].PlatformSpecificData.BoardID != "b-new" {
		t.Errorf("sent: %+v", sent.Platforms)
	}
}

// refreshingBoardRepo is a fakeBoardRepo whose Replace stores the new list.
type refreshingBoardRepo struct{ *fakeBoardRepo }

func (r *refreshingBoardRepo) Replace(_ context.Context, accountID string, boards []models.SocialAccountBoard, _ time.Time) error {
	r.boards[accountID] = boards
	return nil
}

// A failed read of the account's settings retries instead of guessing them.
func TestSubmitPinterestRetriesWhenTheAccountCantBeRead(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{"p_test": {{ID: "pin-acc", Platform: "pinterest"}}})
	deps.SocialAccountRepo = &failingGetActive{fakeAccountRepo: deps.SocialAccountRepo.(*fakeAccountRepo)}
	deps.BoardRepo = &fakeBoardRepo{boards: map[string][]models.SocialAccountBoard{"pin-acc": {{BoardID: "b1", IsDefault: true}}}}
	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID: "pin-read", PlatformID: pinterestSqid, PlatformPostType: "image-post", Title: "T", Content: "c",
		CTAUrl: "https://ogen.app/x", Status: models.PostStatusScheduled, ScheduledAt: &now,
		Platform: &models.Platform{ID: pinterestSqid, Name: "Pinterest", TextConstraints: models.TextConstraints{DestinationLink: true}},
	}
	postRepo.put(post)
	if err := (&queues.SubmitPostProcessor{Deps: deps}).Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err == nil {
		t.Fatal("want a retryable error")
	}
	if got, _ := postRepo.GetByID(t.Context(), post.ID); got.Status != models.PostStatusScheduled {
		t.Errorf("status %q, want still scheduled", got.Status)
	}
}

// failingGetActive resolves accounts but can't read one by id.
type failingGetActive struct{ *fakeAccountRepo }

func (f *failingGetActive) GetActive(context.Context, string, string) (*models.SocialAccount, error) {
	return nil, errors.New("db down")
}

func TestSubmitPinterestUsesTheCampaignBoardBeforeTheAccountDefault(t *testing.T) {
	boards := []models.SocialAccountBoard{{BoardID: "b1", IsDefault: true}, {BoardID: "b3"}}
	sent, _ := pinterestSubmit(t, models.SocialAccount{ID: "pin-acc"}, boards, func(p *models.Post) {
		p.Campaign.TargetPlatforms = models.CampaignPlatforms{{ID: pinterestSqid,
			Options: &models.CampaignPlatformOptions{DefaultBoards: map[string]string{"pin-acc": "b3"}}}}
	})
	if got := sent.Platforms[0].PlatformSpecificData.BoardID; got != "b3" {
		t.Errorf("board: got %q want the campaign's b3", got)
	}
}

// With nothing stored, the board is checked on Zernio: a Pinterest account
// listing no boards at all holds the pin instead of publishing to a deleted
// board.
func TestSubmitPinterestHoldsAPinWhenPinterestListsNoBoards(t *testing.T) {
	sent, got := pinterestSubmit(t, models.SocialAccount{ID: "pin-acc"}, nil, func(p *models.Post) {
		p.PlatformOptions = &models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: "b7"}}
	})
	if len(sent.Platforms) != 0 || !strings.HasPrefix(got.FailureReason, "board_missing:") {
		t.Errorf("sent %+v, reason %q", sent.Platforms, got.FailureReason)
	}
}
