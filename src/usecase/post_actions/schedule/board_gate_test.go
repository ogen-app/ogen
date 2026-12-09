package schedule

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/pinterestboards"
)

type fakeBoardRepo struct {
	boards []models.SocialAccountBoard
}

func (r *fakeBoardRepo) List(context.Context, string) ([]models.SocialAccountBoard, error) {
	return r.boards, nil
}
func (r *fakeBoardRepo) Get(context.Context, string, string) (*models.SocialAccountBoard, error) {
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

type fakeCampaigns map[string]*models.Campaign

func (f fakeCampaigns) GetByID(_ context.Context, id string) (*models.Campaign, error) {
	if c, ok := f[id]; ok {
		return c, nil
	}
	return nil, sql.ErrNoRows
}

func TestCheckBoard(t *testing.T) {
	ctx := t.Context()
	pin := map[string][]models.SocialAccount{"p_test": {{ID: "pin-1", Platform: "pinterest"}}}
	service := func(boards ...models.SocialAccountBoard) *Service {
		s := gateService(pin)
		s.SetBoardGate(pinterestboards.New(nil, &fakeBoardRepo{boards: boards}), fakeCampaigns{
			"camp-new": {ID: "camp-new", TargetPlatforms: models.CampaignPlatforms{
				{ID: "pin", Options: &models.CampaignPlatformOptions{DefaultBoards: map[string]string{"pin-1": "b2"}}},
			}},
		})
		return s
	}
	withBoard := func(id string) *models.Post {
		return &models.Post{PlatformOptions: &models.PlatformOptions{Pinterest: &models.PinterestOptions{BoardID: id}}}
	}

	if err := service(models.SocialAccountBoard{BoardID: "b1", IsDefault: true}).checkAccountSelection(ctx, &models.Post{}, "pinterest"); err != nil {
		t.Errorf("the account default should do: %v", err)
	}
	if got := reasonOf(t, service(models.SocialAccountBoard{BoardID: "b1"}).checkAccountSelection(ctx, &models.Post{}, "pinterest")); got != "board_required" {
		t.Errorf("no board, no default: %s", got)
	}
	if got := reasonOf(t, service(models.SocialAccountBoard{BoardID: "b1"}).checkAccountSelection(ctx, withBoard("gone"), "pinterest")); got != "board_missing" {
		t.Errorf("deleted board: %s", got)
	}
	campaign := &models.Post{PlatformID: "pin", Campaign: &models.Campaign{TargetPlatforms: models.CampaignPlatforms{
		{ID: "pin", Options: &models.CampaignPlatformOptions{DefaultBoards: map[string]string{"pin-1": "b2"}}},
	}}}
	if err := service(models.SocialAccountBoard{BoardID: "b2"}).checkAccountSelection(ctx, campaign, "pinterest"); err != nil {
		t.Errorf("the campaign default should do: %v", err)
	}
	// Moved to another campaign in the same save: its default counts, not the
	// one the loaded post still carries.
	moved := &models.Post{PlatformID: "pin", CampaignID: "camp-new", Campaign: &models.Campaign{ID: "camp-old"}}
	if err := service(models.SocialAccountBoard{BoardID: "b2"}).checkAccountSelection(ctx, moved, "pinterest"); err != nil {
		t.Errorf("the new campaign's default should do: %v", err)
	}

	if err := gateService(pin).checkAccountSelection(ctx, &models.Post{}, "pinterest"); err != nil {
		t.Errorf("without the board gate the worker decides: %v", err)
	}
}
