package handlers

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestValidateCampaignPlatformOptions(t *testing.T) {
	ok := models.CampaignPlatforms{
		{ID: "pin", Options: &models.CampaignPlatformOptions{DefaultLink: "https://ogen.app/spring", DefaultBoards: map[string]string{"a": "b"}}},
		{ID: "li"},
	}
	if err := validateCampaignPlatformOptions(ok); err != nil {
		t.Errorf("valid options: %v", err)
	}
	bad := models.CampaignPlatforms{{ID: "pin", Options: &models.CampaignPlatformOptions{DefaultLink: "ogen spring"}}}
	if err := validateCampaignPlatformOptions(bad); err == nil {
		t.Error("an invalid default link passed")
	}
}
