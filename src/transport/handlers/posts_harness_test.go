package handlers_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/transport/handlers"
)

// postsHarness is an app with sign-in and campaigns served, and the post
// repositories a post handler test wires its handlers over.
type postsHarness struct {
	app       *fiber.App
	auth      fiber.Handler
	posts     repository.PostRepository
	versions  repository.PostVersionRepository
	platforms repository.PlatformRepository
	atts      repository.PostAttachmentRepository
	logs      repository.PostLogRepository
}

// newPostsHarness serves sessions and campaigns over db. The app renders an
// error as {"error": message} with its fiber status.
func newPostsHarness(db *bun.DB) *postsHarness {
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			if e, ok := err.(*fiber.Error); ok {
				code = e.Code
			}
			return c.Status(code).JSON(fiber.Map{"error": err.Error()})
		},
	})
	userRepo := repository.NewUserRepository(db)
	sessionRepo := repository.NewSessionRepository(db)
	platformRepo := repository.NewPlatformRepository(db)
	campaignTypeRepo := repository.NewCampaignTypeRepository(db)
	campaignRepo := repository.NewCampaignRepository(db, repository.NewTagRepository(db), platformRepo, campaignTypeRepo)
	auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
	handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
	handlers.NewCampaignsHandler(campaignRepo, campaignTypeRepo, auth, nil, nil, nil, handlers.CampaignsOptions{}).Register(app)
	return &postsHarness{
		app:       app,
		auth:      auth,
		posts:     repository.NewPostRepository(db),
		versions:  repository.NewPostVersionRepository(db),
		platforms: platformRepo,
		atts:      repository.NewPostAttachmentRepository(db),
		logs:      repository.NewPostLogRepository(db),
	}
}

// call sends payload (none when nil) as JSON with cookie.
func (h *postsHarness) call(cookie *http.Cookie, method, path string, payload any) *http.Response {
	GinkgoHelper()
	var body io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	resp, err := h.app.Test(req, -1)
	Expect(err).NotTo(HaveOccurred())
	return resp
}

// createCampaign creates a campaign named name and returns its id.
func (h *postsHarness) createCampaign(cookie *http.Cookie, name string) string {
	GinkgoHelper()
	resp := h.call(cookie, "POST", "/api/campaigns", fiber.Map{"name": name, "campaign_type_id": "Uk"})
	Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
	var c models.Campaign
	Expect(json.NewDecoder(resp.Body).Decode(&c)).To(Succeed())
	return c.ID
}
