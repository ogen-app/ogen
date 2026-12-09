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
	for _, link := range []string{"ogen spring", "http://ogen.app/spring", "https://bit.ly/spring"} {
		bad := models.CampaignPlatforms{{ID: "pin", Options: &models.CampaignPlatformOptions{DefaultLink: link}}}
		if err := validateCampaignPlatformOptions(bad); err == nil {
			t.Errorf("default link %q passed, but a pin couldn't publish it", link)
		}
	}
}
