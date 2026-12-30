package handlers

import (
	"context"
	"database/sql"
	"errors"
	"html"
	"net/url"
	"regexp"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/marketing"
)

// SecretResolver resolves a named secret (e.g. email_link_secret) per call so a
// rotation takes effect with no restart. Satisfied by an adapter over
// secrets.Store in server wiring.
type SecretResolver func(ctx context.Context) (string, error)

// MarketingPrefs reads and changes contacts' marketing choices.
// *marketing.Service implements it.
type MarketingPrefs interface {
	Standing(ctx context.Context, c *models.EmailContact) (marketing.Standing, error)
	SetTopics(ctx context.Context, c *models.EmailContact, set map[string]bool, ch marketing.Change) error
	UnsubscribeAll(ctx context.Context, email string, source models.EmailSuppressionSource) error
	Resubscribe(ctx context.Context, email string) error
	ContactByEmail(ctx context.Context, email string) (*models.EmailContact, error)
	ContactForAccount(ctx context.Context, accountID string) (*models.EmailContact, error)
	Topic(ctx context.Context, key string) (*models.EmailTopic, error)
	ConfirmContact(ctx context.Context, id, address string) (*models.EmailContact, error)
}

// EmailHandler serves the public unsubscribe surface linked from marketing
// email. A link names a topic when its email had one: it turns off just that
// topic. A link with no topic (older email) unsubscribes the address from all
// marketing email.
//
// The link (GET) verifies the token and renders a confirmation page but NEVER
// mutates — so a mail scanner / link prefetcher issuing a GET can't unsubscribe
// a user. Changes happen only on a POST: the confirmation form (/confirm)
// and the RFC 8058 one-click. A resubscribe POST undoes the change. The token
// is the capability, so no auth is required.
type EmailHandler struct {
	prefs      MarketingPrefs
	linkSecret SecretResolver
}

// NewEmailHandler constructs the unsubscribe handler.
func NewEmailHandler(prefs MarketingPrefs, linkSecret SecretResolver) *EmailHandler {
	return &EmailHandler{prefs: prefs, linkSecret: linkSecret}
}

// Register mounts the public routes (no auth — token-gated).
func (h *EmailHandler) Register(app *fiber.App) {
	app.Get("/api/email/unsubscribe", h.Unsubscribe)
	app.Post("/api/email/unsubscribe/confirm", h.UnsubscribeConfirm)
	app.Post("/api/email/unsubscribe", h.UnsubscribeOneClick)
	app.Post("/api/email/resubscribe", h.Resubscribe)
	app.Get("/api/email/confirm", h.ConfirmPage)
	app.Post("/api/email/confirm", h.Confirm)
}

// ConfirmPage godoc
// @Summary      Confirm an imported contact (link)
// @Description  Verifies the confirmation token and renders a page with a Confirm button. GET changes nothing, so a link scanner can't confirm on someone's behalf.
// @Tags         email
// @Produce      html
// @Param        token  query  string  true  "Signed confirmation token"
// @Success      200  {string}  string  "Confirmation page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/confirm [get]
func (h *EmailHandler) ConfirmPage(c *fiber.Ctx) error {
	if _, _, _, err := h.confirmToken(c); err != nil {
		return unsubscribePageError(c, err)
	}
	return c.Type("html").SendString(brandedPage("Confirm", "Confirm you'd like emails from Ogen",
		"You were added to Ogen's mailing list. Confirm to start getting product news and tips; you can change what you get at any time.",
		tokenForm("/api/email/confirm", tokenFrom(c), "Confirm")))
}

// Confirm godoc
// @Summary      Confirm an imported contact (form POST)
// @Description  Verifies the token and confirms the contact, so marketing email can reach them.
// @Tags         email
// @Accept       x-www-form-urlencoded
// @Produce      html
// @Param        token  formData  string  true  "Signed confirmation token"
// @Success      200  {string}  string  "Confirmed page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/confirm [post]
func (h *EmailHandler) Confirm(c *fiber.Ctx) error {
	contactID, address, secret, err := h.confirmToken(c)
	if err != nil {
		return unsubscribePageError(c, err)
	}
	contact, err := h.prefs.ConfirmContact(reqCtx(c), contactID, address)
	if errors.Is(err, sql.ErrNoRows) {
		return unsubscribePageError(c, email.ErrInvalidToken)
	}
	if err != nil {
		return err
	}
	return c.Type("html").SendString(brandedPage("Confirmed", "You're subscribed",
		"Thanks for confirming. Choose which emails you'd like below.",
		preferencesLink(preferencesURL(secret, contact.Email))))
}

// confirmToken verifies a confirmation token and returns the contact and the
// address it was sent to, with the link secret.
func (h *EmailHandler) confirmToken(c *fiber.Ctx) (contactID, address, secret string, err error) {
	token := tokenFrom(c)
	if token == "" {
		return "", "", "", email.ErrInvalidToken
	}
	secret, err = h.linkSecret(reqCtx(c))
	if err != nil {
		return "", "", "", err
	}
	if secret == "" {
		return "", "", "", email.ErrInvalidToken
	}
	subject, err := email.VerifyScoped(secret, email.ScopeContactConfirm, token, time.Now().UTC())
	if err != nil {
		return "", "", "", err
	}
	contactID, address, ok := email.ParseContactConfirmSubject(subject)
	if !ok {
		return "", "", "", email.ErrInvalidToken
	}
	return contactID, address, secret, nil
}

// unsubscribeLink is what a verified unsubscribe link names: the address,
// and for a topic link the topic and the email it came in.
type unsubscribeLink struct {
	token   string
	address string
	topic   string
	logID   string
}

// Unsubscribe godoc
// @Summary      Unsubscribe landing (link)
// @Description  Verifies a signed token and renders a confirmation page.
// @Description  Idempotent — GET never changes anything (so prefetchers / mail
// @Description  scanners can't unsubscribe a user); the form POSTs to /confirm.
// @Description  A link with a topic asks about that topic only.
// @Tags         email
// @Produce      html
// @Param        token  query  string  true   "Signed unsubscribe token"
// @Param        topic  query  string  false  "Topic the token is for"
// @Param        e      query  string  false  "Email the link came in"
// @Success      200  {string}  string  "Confirmation page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/unsubscribe [get]
func (h *EmailHandler) Unsubscribe(c *fiber.Ctx) error {
	link, secret, err := h.resolve(c)
	if err != nil {
		return unsubscribePageError(c, err)
	}
	if link.topic == "" {
		return c.Type("html").SendString(unsubscribeConfirmPage(link.token))
	}
	return c.Type("html").SendString(topicUnsubscribeConfirmPage(link, h.topicName(reqCtx(c), link.topic), preferencesURL(secret, link.address)))
}

// UnsubscribeConfirm godoc
// @Summary      Confirm unsubscribe (form POST)
// @Description  Verifies the token and turns off the link's topic, or, for a
// @Description  link with no topic, suppresses the address from all marketing
// @Description  email. Renders the success page with an undo.
// @Tags         email
// @Accept       x-www-form-urlencoded
// @Produce      html
// @Param        token  formData  string  true   "Signed unsubscribe token"
// @Param        topic  formData  string  false  "Topic the token is for"
// @Param        e      formData  string  false  "Email the link came in"
// @Success      200  {string}  string  "Unsubscribed page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/unsubscribe/confirm [post]
func (h *EmailHandler) UnsubscribeConfirm(c *fiber.Ctx) error {
	link, secret, err := h.resolve(c)
	if err != nil {
		return unsubscribePageError(c, err)
	}
	if err := h.unsubscribe(reqCtx(c), link); err != nil {
		return err
	}
	if link.topic == "" {
		return c.Type("html").SendString(unsubscribeOKPage(link.token))
	}
	return c.Type("html").SendString(topicUnsubscribedPage(link, h.topicName(reqCtx(c), link.topic), preferencesURL(secret, link.address)))
}

// UnsubscribeOneClick godoc
// @Summary      One-click unsubscribe (RFC 8058)
// @Description  The POST target advertised in the List-Unsubscribe-Post header:
// @Description  turns off the link's topic, or all marketing email for a link
// @Description  with no topic.
// @Tags         email
// @Param        token  query  string  false  "Signed unsubscribe token"
// @Param        topic  query  string  false  "Topic the token is for"
// @Param        e      query  string  false  "Email the link came in"
// @Success      200  "Unsubscribed"
// @Failure      400  {object}  map[string]string
// @Router       /api/email/unsubscribe [post]
func (h *EmailHandler) UnsubscribeOneClick(c *fiber.Ctx) error {
	link, _, err := h.resolve(c)
	if err != nil {
		return tokenErrorJSON(err)
	}
	if err := h.unsubscribe(reqCtx(c), link); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusOK)
}

// Resubscribe godoc
// @Summary      Resubscribe to marketing email
// @Description  Verifies the token and undoes the unsubscribe: turns the
// @Description  link's topic back on, or, for a link with no topic, removes the
// @Description  marketing suppression. A hard-bounce/complaint suppression is
// @Description  left in place.
// @Tags         email
// @Accept       x-www-form-urlencoded
// @Produce      html
// @Param        token  formData  string  true   "Signed unsubscribe token"
// @Param        topic  formData  string  false  "Topic the token is for"
// @Success      200  {string}  string  "Resubscribed page"
// @Failure      400  {string}  string  "Invalid or expired token"
// @Router       /api/email/resubscribe [post]
func (h *EmailHandler) Resubscribe(c *fiber.Ctx) error {
	link, secret, err := h.resolve(c)
	if err != nil {
		return unsubscribePageError(c, err)
	}
	ctx := reqCtx(c)
	if link.topic == "" {
		if err := h.prefs.Resubscribe(ctx, link.address); err != nil {
			return err
		}
		return c.Type("html").SendString(resubscribeOKPage())
	}
	contact, err := h.prefs.ContactByEmail(ctx, link.address)
	if errors.Is(err, sql.ErrNoRows) {
		// The address is no longer a contact, so its unsubscribe fell back to
		// everything (see unsubscribe); undo that.
		if err := h.prefs.Resubscribe(ctx, link.address); err != nil {
			return err
		}
		return c.Type("html").SendString(resubscribeOKPage())
	}
	if err != nil {
		return err
	}
	err = h.prefs.SetTopics(ctx, contact, map[string]bool{link.topic: true}, marketing.Change{Source: models.TopicChoiceLink, EmailLogID: link.logID})
	if errors.Is(err, marketing.ErrUnknownTopic) {
		return unsubscribePageError(c, email.ErrInvalidToken)
	}
	if err != nil {
		return err
	}
	return c.Type("html").SendString(topicResubscribedPage(h.topicName(ctx, link.topic), preferencesURL(secret, link.address)))
}

// unsubscribe turns off the link's topic, or unsubscribes the address from
// all marketing email for a link with no topic. A topic link for an address
// that is no longer a contact unsubscribes it from everything, the only
// choice it can still hold; one for a topic since deleted changes nothing.
func (h *EmailHandler) unsubscribe(ctx context.Context, link unsubscribeLink) error {
	if link.topic == "" {
		return h.prefs.UnsubscribeAll(ctx, link.address, models.EmailSuppressionSourceUser)
	}
	contact, err := h.prefs.ContactByEmail(ctx, link.address)
	if errors.Is(err, sql.ErrNoRows) {
		return h.prefs.UnsubscribeAll(ctx, link.address, models.EmailSuppressionSourceUser)
	}
	if err != nil {
		return err
	}
	err = h.prefs.SetTopics(ctx, contact, map[string]bool{link.topic: false}, marketing.Change{Source: models.TopicChoiceLink, EmailLogID: link.logID})
	if errors.Is(err, marketing.ErrUnknownTopic) {
		return nil
	}
	return err
}

// topicName is a topic's display name, or its key when it can't be read.
func (h *EmailHandler) topicName(ctx context.Context, key string) string {
	if t, err := h.prefs.Topic(ctx, key); err == nil {
		return t.Name
	}
	return key
}

// tokenFrom extracts the signed token from the query or the form body.
func tokenFrom(c *fiber.Ctx) string {
	return paramFrom(c, "token")
}

// paramFrom reads a link parameter from the query or the form body.
func paramFrom(c *fiber.Ctx, name string) string {
	if v := c.Query(name); v != "" {
		return v
	}
	return c.FormValue(name)
}

// isTokenError reports whether err is a bad/expired token (→ 400), as opposed to
// a server error (→ 500).
func isTokenError(err error) bool {
	return errors.Is(err, email.ErrInvalidToken) || errors.Is(err, email.ErrExpiredToken)
}

// emailLogIDPattern bounds the unsigned e= parameter to what an email_logs id
// looks like, so junk never reaches a stored choice.
var emailLogIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// resolve verifies the link's token for its topic (or for the whole address
// when it names none) and returns what it authorises, with the link secret
// for building follow-on links. A missing/forged/expired token yields
// email.ErrInvalidToken / ErrExpiredToken; a secret-read failure returns that
// error (mapped to 500).
func (h *EmailHandler) resolve(c *fiber.Ctx) (unsubscribeLink, string, error) {
	link := unsubscribeLink{token: tokenFrom(c), topic: paramFrom(c, "topic")}
	if link.token == "" {
		return link, "", email.ErrInvalidToken
	}
	secret, err := h.linkSecret(reqCtx(c))
	if err != nil {
		return link, "", err
	}
	if secret == "" {
		return link, "", email.ErrInvalidToken
	}
	now := time.Now().UTC()
	if link.topic == "" {
		link.address, err = email.VerifyUnsubscribe(secret, link.token, now)
	} else {
		link.address, err = email.VerifyScoped(secret, email.TopicScope(link.topic), link.token, now)
	}
	if e := paramFrom(c, "e"); emailLogIDPattern.MatchString(e) {
		link.logID = e
	}
	return link, secret, err
}

// preferencesURL is the hosted preferences page for an address, relative to
// the API host the unsubscribe pages are served from.
func preferencesURL(secret, address string) string {
	token := email.SignUnsubscribe(secret, repository.NormalizeEmail(address), time.Now().UTC())
	return "/api/email/preferences?token=" + url.QueryEscape(token)
}

func unsubscribePageError(c *fiber.Ctx, err error) error {
	if isTokenError(err) {
		return c.Status(fiber.StatusBadRequest).Type("html").SendString(unsubscribeInvalidPage())
	}
	return err // secret-read / server error → 500
}

// --- Branded pages (Ogen / Harbor) ---------------------------------------
//
// Server-rendered so the flow works regardless of SPA availability, matching
// the email design: warm beige page, white hairline card, near-black ink,
// black uppercase CTA, Zalando type with a system fallback.

const emailPageFonts = `<link rel="preconnect" href="https://fonts.googleapis.com">` +
	`<link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>` +
	`<link href="https://fonts.googleapis.com/css2?family=Zalando+Sans:wght@400;600;700&family=Zalando+Sans+Expanded:wght@600;700&display=swap" rel="stylesheet">`

// brandedPage wraps a heading + body (+ optional action HTML) in the Ogen card
// layout. heading/title are HTML-escaped; body and action are trusted static
// markup built below (any token inside action is escaped at its call site).
func brandedPage(title, heading, body, action string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>` + html.EscapeString(title) + ` · Ogen</title>` + emailPageFonts +
		`</head>` +
		`<body style="margin:0;background:#f2f1ef;font-family:'Zalando Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#151515;">` +
		`<table role="presentation" width="100%" cellpadding="0" cellspacing="0"><tr><td align="center" style="padding:64px 20px;">` +
		`<table role="presentation" width="460" cellpadding="0" cellspacing="0" style="max-width:460px;width:100%;">` +
		`<tr><td style="padding:0 4px 16px;font-family:'Zalando Sans Expanded','Zalando Sans',sans-serif;font-size:18px;font-weight:700;color:#151515;">Ogen</td></tr>` +
		`<tr><td style="background:#ffffff;border:1px solid #e0deda;border-radius:4px;padding:40px 32px;">` +
		`<h1 style="margin:0 0 12px;font-family:'Zalando Sans Expanded','Zalando Sans',sans-serif;font-size:22px;line-height:28px;font-weight:700;color:#151515;">` + html.EscapeString(heading) + `</h1>` +
		`<p style="margin:0;font-size:15px;line-height:24px;color:#57534d;">` + body + `</p>` +
		action +
		`</td></tr></table></td></tr></table></body></html>`
}

// brandButton is the black, uppercase, sharp-cornered CTA used on the pages.
func brandButton(label string) string {
	return `<button type="submit" style="margin-top:24px;background:#151515;color:#ffffff;border:0;border-radius:3px;` +
		`padding:12px 22px;font:600 13px/1 'Zalando Sans',-apple-system,sans-serif;letter-spacing:.05em;` +
		`text-transform:uppercase;cursor:pointer;">` + html.EscapeString(label) + `</button>`
}

func tokenForm(action, token, buttonLabel string) string {
	return `<form method="post" action="` + action + `">` +
		`<input type="hidden" name="token" value="` + html.EscapeString(token) + `">` +
		brandButton(buttonLabel) + `</form>`
}

func unsubscribeConfirmPage(token string) string {
	return brandedPage("Unsubscribe", "Unsubscribe from marketing emails?",
		"You'll stop receiving marketing emails from Ogen. Essential account emails may still be sent.",
		tokenForm("/api/email/unsubscribe/confirm", token, "Unsubscribe"))
}

func unsubscribeOKPage(token string) string {
	return brandedPage("Unsubscribed", "You're unsubscribed",
		"You'll no longer receive marketing emails from Ogen. Changed your mind?",
		tokenForm("/api/email/resubscribe", token, "Resubscribe"))
}

func resubscribeOKPage() string {
	return brandedPage("Resubscribed", "You're resubscribed",
		"You'll receive marketing emails from Ogen again. You can unsubscribe any time from the link in each email.",
		"")
}

func unsubscribeInvalidPage() string {
	return brandedPage("Invalid link", "This link is no longer valid",
		"The unsubscribe link is invalid or has expired. Please use the link in a more recent email.",
		"")
}

// topicForm is a token form that also carries the link's topic and email.
func topicForm(action string, link unsubscribeLink, buttonLabel string) string {
	return `<form method="post" action="` + action + `">` +
		`<input type="hidden" name="token" value="` + html.EscapeString(link.token) + `">` +
		`<input type="hidden" name="topic" value="` + html.EscapeString(link.topic) + `">` +
		`<input type="hidden" name="e" value="` + html.EscapeString(link.logID) + `">` +
		brandButton(buttonLabel) + `</form>`
}

// preferencesLink is the quiet "manage everything" link under a page's
// action.
func preferencesLink(prefsURL string) string {
	return `<p style="margin:20px 0 0;font-size:14px;line-height:22px;">` +
		`<a href="` + html.EscapeString(prefsURL) + `" style="color:#151515;">Manage all email preferences</a></p>`
}

func topicUnsubscribeConfirmPage(link unsubscribeLink, topicName, prefsURL string) string {
	return brandedPage("Unsubscribe", "Unsubscribe from "+topicName+"?",
		"You'll stop getting "+html.EscapeString(topicName)+" emails from Ogen. Other topics and account emails aren't affected.",
		topicForm("/api/email/unsubscribe/confirm", link, "Unsubscribe")+preferencesLink(prefsURL))
}

func topicUnsubscribedPage(link unsubscribeLink, topicName, prefsURL string) string {
	return brandedPage("Unsubscribed", "You're unsubscribed from "+topicName,
		"You won't get "+html.EscapeString(topicName)+" emails from Ogen any more. Clicked by mistake?",
		topicForm("/api/email/resubscribe", link, "Undo")+preferencesLink(prefsURL))
}

func topicResubscribedPage(topicName, prefsURL string) string {
	return brandedPage("Resubscribed", topicName+" is back on",
		"You'll get "+html.EscapeString(topicName)+" emails from Ogen again.",
		preferencesLink(prefsURL))
}
