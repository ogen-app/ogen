package handlers

import (
	"context"
	"database/sql"
	"errors"
	"html"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/marketing"
)

// WeeklyReportMemberships reads and sets the weekly report of an account's
// owner memberships.
type WeeklyReportMemberships interface {
	WeeklyReportPrefs
	OwnerMemberships(ctx context.Context, accountID string) ([]repository.ReportMembership, error)
}

// EmailPreferencesHandler serves a person's email choices: the hosted
// preferences page linked from email (the address token is the capability)
// and the signed-in /api/me/email-preferences behind the in-app settings.
// Both show one switch per topic and the weekly report of each workspace the
// person owns.
type EmailPreferencesHandler struct {
	prefs      MarketingPrefs
	weekly     WeeklyReportMemberships
	linkSecret SecretResolver
	auth       fiber.Handler
}

// NewEmailPreferencesHandler wires the handler.
func NewEmailPreferencesHandler(prefs MarketingPrefs, weekly WeeklyReportMemberships, linkSecret SecretResolver, auth fiber.Handler) *EmailPreferencesHandler {
	return &EmailPreferencesHandler{prefs: prefs, weekly: weekly, linkSecret: linkSecret, auth: auth}
}

// Register mounts the routes. The preferences page is public (token-gated);
// /api/me/email-preferences needs a session.
func (h *EmailPreferencesHandler) Register(app *fiber.App) {
	app.Get("/api/email/preferences", h.Page)
	app.Post("/api/email/preferences", h.SavePage)
	app.Get("/api/me/email-preferences", h.auth, h.GetPreferences)
	app.Patch("/api/me/email-preferences", h.auth, h.UpdatePreferences)
}

// emailTopicPreference is one topic switch.
type emailTopicPreference struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Subscribed  bool   `json:"subscribed"`
}

// emailPreferences is the signed-in person's email settings. WeeklyReport is
// for the active workspace and null when they don't own it.
// DeliveryBlocked is a bounce or spam report that stops all email to the
// address.
type emailPreferences struct {
	Topics          []emailTopicPreference `json:"topics"`
	WeeklyReport    *bool                  `json:"weekly_report"`
	DeliveryBlocked bool                   `json:"delivery_blocked"`
}

// emailPreferencesPatch is the PATCH body; omitted fields are left as they
// are. Topics maps a topic key to on or off.
type emailPreferencesPatch struct {
	Topics       map[string]bool `json:"topics"`
	WeeklyReport *bool           `json:"weekly_report"`
}

// GetPreferences godoc
// @Summary      Email preferences
// @Description  The signed-in person's email topics, the weekly report of the active workspace (null when they don't own it), and whether delivery to their address is blocked.
// @Tags         email
// @Produce      json
// @Security     CookieAuth
// @Success      200  {object}  emailPreferences
// @Failure      401  {object}  map[string]string
// @Router       /api/me/email-preferences [get]
func (h *EmailPreferencesHandler) GetPreferences(c *fiber.Ctx) error {
	s, err := sessionFrom(c)
	if err != nil {
		return err
	}
	out, err := h.preferences(reqCtx(c), s)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

// UpdatePreferences godoc
// @Summary      Update email preferences
// @Description  Turns topics on or off for the signed-in person, and the weekly report of the active workspace when they own it. Turning a topic on after unsubscribing from everything leaves the other topics off.
// @Tags         email
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        body  body  emailPreferencesPatch  true  "Preferences to change"
// @Success      200  {object}  emailPreferences
// @Failure      400  {object}  map[string]string
// @Failure      401  {object}  map[string]string
// @Router       /api/me/email-preferences [patch]
func (h *EmailPreferencesHandler) UpdatePreferences(c *fiber.Ctx) error {
	s, err := sessionFrom(c)
	if err != nil {
		return err
	}
	var body emailPreferencesPatch
	if err := c.BodyParser(&body); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid body")
	}
	ctx := reqCtx(c)
	if len(body.Topics) > 0 {
		contact, err := h.prefs.ContactForAccount(ctx, s.AccountID)
		if err != nil {
			return notFound(err, "account not found")
		}
		err = h.prefs.SetTopics(ctx, contact, body.Topics, marketing.Change{Source: models.TopicChoiceUser})
		if errors.Is(err, marketing.ErrUnknownTopic) {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		if err != nil {
			return err
		}
	}
	if body.WeeklyReport != nil {
		owned, err := h.ownsActive(ctx, s)
		if err != nil {
			return err
		}
		// A member has no weekly report; their switch is ignored.
		if owned {
			if err := h.weekly.SetOptOut(ctx, s.UserID, !*body.WeeklyReport); err != nil {
				return notFound(err, "membership not found")
			}
		}
	}
	out, err := h.preferences(ctx, s)
	if err != nil {
		return err
	}
	return c.JSON(out)
}

func (h *EmailPreferencesHandler) preferences(ctx context.Context, s *models.Session) (emailPreferences, error) {
	contact, err := h.prefs.ContactForAccount(ctx, s.AccountID)
	if err != nil {
		return emailPreferences{}, notFound(err, "account not found")
	}
	st, err := h.prefs.Standing(ctx, contact)
	if err != nil {
		return emailPreferences{}, err
	}
	out := emailPreferences{Topics: make([]emailTopicPreference, 0, len(st.Topics)), DeliveryBlocked: st.Blocked}
	for _, t := range st.Topics {
		out.Topics = append(out.Topics, emailTopicPreference{Key: t.Topic.Key, Name: t.Topic.Name, Description: t.Topic.Description, Subscribed: t.Subscribed})
	}
	owned, err := h.ownsActive(ctx, s)
	if err != nil || !owned {
		return out, err
	}
	optedOut, err := h.weekly.OptedOut(ctx, s.UserID)
	if err != nil {
		return emailPreferences{}, notFound(err, "membership not found")
	}
	out.WeeklyReport = new(!optedOut)
	return out, nil
}

// ownsActive reports whether the session's active membership is an owner's.
func (h *EmailPreferencesHandler) ownsActive(ctx context.Context, s *models.Session) (bool, error) {
	owned, err := h.weekly.OwnerMemberships(ctx, s.AccountID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(owned, func(m repository.ReportMembership) bool { return m.UserID == s.UserID }), nil
}

// preferencesPage is everything the hosted page shows.
type preferencesPage struct {
	token    string
	address  string
	standing marketing.Standing
	weekly   []repository.ReportMembership
	notice   string
}

// Page godoc
// @Summary      Hosted email preferences page
// @Description  Verifies the address token and renders a switch per topic, the weekly report of each workspace the address owns, Save and Unsubscribe from all. GET changes nothing.
// @Tags         email
// @Produce      html
// @Param        token  query  string  true  "Signed address token"
// @Success      200  {string}  string  "Preferences page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/preferences [get]
func (h *EmailPreferencesHandler) Page(c *fiber.Ctx) error {
	page, err := h.load(c)
	if err != nil {
		return unsubscribePageError(c, err)
	}
	return c.Type("html").SendString(page.render())
}

// SavePage godoc
// @Summary      Save the hosted email preferences
// @Description  action=save sets each topic and weekly report to its box; action=unsubscribe_all turns off all marketing email and every weekly report.
// @Tags         email
// @Accept       x-www-form-urlencoded
// @Produce      html
// @Param        token   formData  string  true   "Signed address token"
// @Param        action  formData  string  true   "save or unsubscribe_all"
// @Success      200  {string}  string  "Preferences page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/preferences [post]
func (h *EmailPreferencesHandler) SavePage(c *fiber.Ctx) error {
	page, err := h.load(c)
	if err != nil {
		return unsubscribePageError(c, err)
	}
	var notice string
	switch c.FormValue("action") {
	case "unsubscribe_all":
		err, notice = h.unsubscribeAll(reqCtx(c), page), "You're unsubscribed from all marketing email."
	case "save":
		err, notice = h.save(c, page), "Your preferences are saved."
	default:
		return c.Status(fiber.StatusBadRequest).Type("html").SendString(unsubscribeInvalidPage())
	}
	if err != nil {
		return err
	}
	// Read back what was saved, so the page shows where things now stand.
	if page, err = h.load(c); err != nil {
		return err
	}
	page.notice = notice
	return c.Type("html").SendString(page.render())
}

// load verifies the address token and reads what the page shows.
func (h *EmailPreferencesHandler) load(c *fiber.Ctx) (*preferencesPage, error) {
	token := tokenFrom(c)
	if token == "" {
		return nil, email.ErrInvalidToken
	}
	secret, err := h.linkSecret(reqCtx(c))
	if err != nil {
		return nil, err
	}
	if secret == "" {
		return nil, email.ErrInvalidToken
	}
	address, err := email.VerifyUnsubscribe(secret, token, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	ctx := reqCtx(c)
	contact, err := h.prefs.ContactByEmail(ctx, address)
	if errors.Is(err, sql.ErrNoRows) {
		// An address that is no longer a contact has no topics to show:
		// only the unsubscribe it may hold.
		contact = models.DefaultContactFor(address)
	} else if err != nil {
		return nil, err
	}
	page := &preferencesPage{token: token, address: address}
	if page.standing, err = h.prefs.Standing(ctx, contact); err != nil {
		return nil, err
	}
	if contact.ID == "" {
		page.standing.Topics = nil
	}
	if contact.AccountID != "" {
		if page.weekly, err = h.weekly.OwnerMemberships(ctx, contact.AccountID); err != nil {
			return nil, err
		}
	}
	return page, nil
}

// save applies the boxes: topics whose box differs from where they stand, and
// weekly reports of the address's own workspaces.
func (h *EmailPreferencesHandler) save(c *fiber.Ctx, page *preferencesPage) error {
	ctx := reqCtx(c)
	set := map[string]bool{}
	for _, t := range page.standing.Topics {
		if on := c.FormValue("topic_"+t.Topic.Key) == "on"; on != t.Subscribed {
			set[t.Topic.Key] = on
		}
	}
	if len(set) > 0 {
		contact, err := h.prefs.ContactByEmail(ctx, page.address)
		if err != nil {
			return err
		}
		if err := h.prefs.SetTopics(ctx, contact, set, marketing.Change{Source: models.TopicChoiceUser}); err != nil && !errors.Is(err, marketing.ErrUnknownTopic) {
			return err
		}
	}
	for _, m := range page.weekly {
		if on := c.FormValue("weekly_"+m.UserID) == "on"; on == m.OptedOut {
			if err := h.weekly.SetOptOut(ctx, m.UserID, !on); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	return nil
}

// unsubscribeAll turns off everything the page offers: all marketing email
// and every weekly report.
func (h *EmailPreferencesHandler) unsubscribeAll(ctx context.Context, page *preferencesPage) error {
	if err := h.prefs.UnsubscribeAll(ctx, page.address, models.EmailSuppressionSourceUser); err != nil {
		return err
	}
	for _, m := range page.weekly {
		if m.OptedOut {
			continue
		}
		if err := h.weekly.SetOptOut(ctx, m.UserID, true); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// render draws the page: one checkbox per topic and owned workspace in a
// Save form, and a separate Unsubscribe from all form. No JavaScript.
func (p *preferencesPage) render() string {
	body := "Choose the emails you get at " + html.EscapeString(p.address) + "."
	switch {
	case p.standing.Blocked:
		body += " Email to this address is paused after a bounce or a spam report, so nothing is delivered."
	case p.standing.Unsubscribed:
		body += " You're unsubscribed from all marketing email; tick a topic to get it again."
	}
	var form strings.Builder
	if p.notice != "" {
		form.WriteString(`<p style="margin:20px 0 0;padding:10px 12px;background:#f2f1ef;border-radius:3px;font-size:14px;line-height:20px;color:#151515;">` +
			html.EscapeString(p.notice) + `</p>`)
	}
	form.WriteString(`<form method="post" action="/api/email/preferences">` +
		`<input type="hidden" name="token" value="` + html.EscapeString(p.token) + `">`)
	for _, t := range p.standing.Topics {
		form.WriteString(prefCheckbox("topic_"+t.Topic.Key, t.Topic.Name, t.Topic.Description, t.Subscribed))
	}
	for _, m := range p.weekly {
		form.WriteString(prefCheckbox("weekly_"+m.UserID, "Weekly report: "+m.TenantName, "Last week's publishing and results, every Monday.", !m.OptedOut))
	}
	form.WriteString(`<input type="hidden" name="action" value="save">` + brandButton("Save") + `</form>`)
	if !p.standing.Unsubscribed || len(p.weekly) > 0 {
		form.WriteString(`<form method="post" action="/api/email/preferences">` +
			`<input type="hidden" name="token" value="` + html.EscapeString(p.token) + `">` +
			`<input type="hidden" name="action" value="unsubscribe_all">` +
			`<button type="submit" style="margin-top:16px;background:none;border:0;padding:0;font:400 14px/22px 'Zalando Sans',-apple-system,sans-serif;color:#57534d;text-decoration:underline;cursor:pointer;">Unsubscribe from all</button>` +
			`</form>`)
	}
	return brandedPage("Email preferences", "Email preferences", body, form.String())
}

// prefCheckbox is one labelled switch row.
func prefCheckbox(name, label, description string, checked bool) string {
	state := ""
	if checked {
		state = " checked"
	}
	return `<label style="display:flex;gap:12px;align-items:flex-start;margin-top:20px;cursor:pointer;">` +
		`<input type="checkbox" name="` + html.EscapeString(name) + `"` + state + ` style="margin:4px 0 0;width:16px;height:16px;accent-color:#151515;">` +
		`<span><span style="display:block;font-size:15px;line-height:22px;font-weight:600;color:#151515;">` + html.EscapeString(label) + `</span>` +
		`<span style="display:block;font-size:14px;line-height:20px;color:#57534d;">` + html.EscapeString(description) + `</span></span></label>`
}
