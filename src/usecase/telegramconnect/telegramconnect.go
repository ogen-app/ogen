// Package telegramconnect connects Telegram channels and groups. Telegram has
// no sign-in: the workspace makes Zernio's bot an admin of a chat, then either
// names the chat (direct connect, for a public @username) or sends the bot a
// one-time code from Telegram (any chat, including private ones). Ogen polls
// Zernio for the code on the browser's behalf.
package telegramconnect

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

var (
	// ErrInvalidChat: the input is neither a public username nor a chat id.
	ErrInvalidChat = errors.New("invalid_chat")
	// ErrBotNotAdmin: Zernio can't reach the chat, usually because the bot
	// isn't an admin there yet.
	ErrBotNotAdmin = errors.New(models.PublishIssueBotNotAdmin)
	// ErrCodeExpired: the code was never used within its 15 minutes.
	ErrCodeExpired = errors.New("telegram_code_expired")
	// ErrSessionNotFound: no live code session with that id for the tenant.
	ErrSessionNotFound = errors.New("connection_not_found")
)

// SessionStatusPendingCode marks a connect session waiting for the user to
// send its code to the bot.
const SessionStatusPendingCode = "pending_code"

// DefaultBotUsername is Zernio's Telegram bot.
const DefaultBotUsername = "LateScheduleBot"

// pollEvery is the least time between two Zernio status checks of one code;
// a browser polling faster gets the last known answer.
const pollEvery = 3 * time.Second

// Zernio is the part of the Zernio client the connect uses.
type Zernio interface {
	TelegramConnectDirect(ctx context.Context, profileID, chatID string) (*zernio.TelegramChat, error)
	TelegramConnectCode(ctx context.Context, profileID string) (*zernio.TelegramCode, error)
	TelegramConnectStatus(ctx context.Context, code string) (*zernio.TelegramCodeStatus, error)
}

// Preparer bootstraps the tenant's Zernio profile; connectlink.Service
// satisfies it.
type Preparer interface {
	Prepare(ctx context.Context) (string, error)
}

// Mirror copies the tenant's Zernio accounts into Ogen right away;
// zernio.Worker satisfies it.
type Mirror interface {
	SyncTenant(ctx context.Context) error
}

// Service runs both connect paths.
type Service struct {
	Zernio   Zernio
	Prepare  Preparer
	Mirror   Mirror
	Chats    repository.TelegramChatRepository
	Sessions repository.ZernioConnectSessionRepository
	// NewSessionID mints an unguessable session id.
	NewSessionID func() (string, error)
	// BotUsername is the bot users add as an admin, without the @.
	BotUsername string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Account is a connected chat.
type Account struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	ChatType    string `json:"chat_type"`
}

// Code is an issued connect code.
type Code struct {
	ID          string    `json:"id"`
	Code        string    `json:"code"`
	BotUsername string    `json:"bot_username"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// CodeState is the state of a code session.
type CodeState struct {
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
	Account   *Account  `json:"account,omitempty"`
}

// codeOptions is what a code session keeps in its options.
type codeOptions struct {
	Code string `json:"code"`
	// CheckedAt is when Zernio was last asked about the code.
	CheckedAt time.Time `json:"checked_at,omitzero"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Bot returns the bot's username without the @.
func (s *Service) Bot() string {
	if s.BotUsername == "" {
		return DefaultBotUsername
	}
	return strings.TrimPrefix(s.BotUsername, "@")
}

var (
	usernameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{3,31}$`)
	chatIDRe   = regexp.MustCompile(`^-?[0-9]{5,20}$`)
)

// NormalizeChat turns "@name", "name", "t.me/name" or a numeric chat id into
// what Zernio takes: "@name" or the id.
func NormalizeChat(in string) (string, error) {
	s := strings.TrimSpace(in)
	for _, p := range []string{"https://", "http://"} {
		s = strings.TrimPrefix(s, p)
	}
	for _, p := range []string{"www.t.me/", "t.me/", "telegram.me/"} {
		if rest, ok := strings.CutPrefix(s, p); ok {
			s, _, _ = strings.Cut(rest, "/")
			break
		}
	}
	s = strings.TrimSuffix(s, "/")
	if chatIDRe.MatchString(s) {
		return s, nil
	}
	s = strings.TrimPrefix(s, "@")
	if !usernameRe.MatchString(s) {
		return "", ErrInvalidChat
	}
	return "@" + s, nil
}

// Direct connects a chat the bot is already an admin of.
func (s *Service) Direct(ctx context.Context, chat string) (*Account, error) {
	chatID, err := NormalizeChat(chat)
	if err != nil {
		return nil, err
	}
	profileID, err := s.Prepare.Prepare(ctx)
	if err != nil {
		return nil, err
	}
	got, err := s.Zernio.TelegramConnectDirect(ctx, profileID, chatID)
	if err != nil {
		if zernio.IsStatus(err, http.StatusBadRequest) || zernio.IsStatus(err, http.StatusNotFound) {
			return nil, ErrBotNotAdmin
		}
		return nil, err
	}
	return s.finish(ctx, got), nil
}

// StartCode mints a one-time code and the session the browser polls.
func (s *Service) StartCode(ctx context.Context) (*Code, error) {
	tenantID, ok := tenantctx.From(ctx)
	if !ok {
		return nil, errors.New("no_tenant")
	}
	profileID, err := s.Prepare.Prepare(ctx)
	if err != nil {
		return nil, err
	}
	code, err := s.Zernio.TelegramConnectCode(ctx, profileID)
	if err != nil {
		return nil, err
	}
	id, err := s.NewSessionID()
	if err != nil {
		return nil, err
	}
	now := s.now()
	expires := code.ExpiresAt.UTC()
	if expires.IsZero() || expires.Before(now) {
		expires = now.Add(15 * time.Minute)
	}
	opts, err := json.Marshal(codeOptions{Code: code.Code})
	if err != nil {
		return nil, err
	}
	if err := s.Sessions.Create(ctx, &models.ZernioConnectSession{
		ID:        id,
		TenantID:  tenantID,
		ProfileID: profileID,
		Platform:  "telegram",
		Status:    SessionStatusPendingCode,
		Options:   opts,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: expires,
	}); err != nil {
		return nil, err
	}
	return &Code{ID: id, Code: code.Code, BotUsername: cmpBot(code.BotUsername, s.Bot()), ExpiresAt: expires}, nil
}

func cmpBot(fromZernio, fallback string) string {
	if b := strings.TrimPrefix(strings.TrimSpace(fromZernio), "@"); b != "" {
		return b
	}
	return fallback
}

// PollCode reports the state of the caller's code session, asking Zernio at
// most once per pollEvery. A connected code finishes the connect and ends the
// session; an expired one ends it too.
func (s *Service) PollCode(ctx context.Context, id string) (*CodeState, error) {
	now := s.now()
	sess, err := s.Sessions.GetLive(ctx, id, now)
	if err != nil {
		return nil, ErrSessionNotFound
	}
	tenantID, ok := tenantctx.From(ctx)
	if !ok || sess.TenantID != tenantID || sess.Status != SessionStatusPendingCode {
		return nil, ErrSessionNotFound
	}
	pending := &CodeState{Status: zernio.TelegramCodePending, ExpiresAt: sess.ExpiresAt}
	var opts codeOptions
	if err := json.Unmarshal(sess.Options, &opts); err != nil || opts.Code == "" {
		return nil, ErrSessionNotFound
	}
	if !opts.CheckedAt.IsZero() && now.Sub(opts.CheckedAt) < pollEvery {
		return pending, nil
	}
	st, err := s.Zernio.TelegramConnectStatus(ctx, opts.Code)
	if err != nil {
		if zernio.IsStatus(err, http.StatusNotFound) || zernio.IsStatus(err, http.StatusGone) {
			s.end(ctx, id)
			return nil, ErrCodeExpired
		}
		return nil, err
	}
	switch st.Status {
	case zernio.TelegramCodeConnected:
		s.end(ctx, id)
		if st.Chat == nil || st.Chat.AccountID == "" {
			return nil, errors.New("zernio: telegram code connected without an account")
		}
		return &CodeState{Status: zernio.TelegramCodeConnected, ExpiresAt: sess.ExpiresAt, Account: s.finish(ctx, st.Chat)}, nil
	case zernio.TelegramCodeExpired:
		s.end(ctx, id)
		return nil, ErrCodeExpired
	}
	opts.CheckedAt = now
	if raw, err := json.Marshal(opts); err == nil {
		sess.Options = raw
	}
	sess.UpdatedAt = now
	if err := s.Sessions.Update(ctx, sess); err != nil {
		slog.WarnContext(ctx, "telegram connect: session touch failed", logging.AttrComponent, "telegramconnect", logging.AttrError, err)
	}
	return pending, nil
}

func (s *Service) end(ctx context.Context, id string) {
	if err := s.Sessions.Delete(ctx, id); err != nil {
		slog.WarnContext(ctx, "telegram connect: session delete failed", logging.AttrComponent, "telegramconnect", logging.AttrError, err)
	}
}

// finish mirrors the new account at once and stores the chat on it: the chat
// type only comes back in the connect answer, never in Zernio's account list.
func (s *Service) finish(ctx context.Context, chat *zernio.TelegramChat) *Account {
	if s.Mirror != nil {
		if err := s.Mirror.SyncTenant(ctx); err != nil {
			slog.WarnContext(ctx, "telegram connect: mirror failed", logging.AttrComponent, "telegramconnect", logging.AttrError, err)
		}
	}
	if s.Chats != nil {
		found, err := s.Chats.SetTelegramChat(ctx, chat.AccountID, chat.ChatType, chat.ChatID)
		switch {
		case err != nil:
			slog.WarnContext(ctx, "telegram connect: chat not stored", logging.AttrComponent, "telegramconnect", "account_id", chat.AccountID, logging.AttrError, err)
		case !found:
			slog.WarnContext(ctx, "telegram connect: account not mirrored yet, chat type not stored", logging.AttrComponent, "telegramconnect", "account_id", chat.AccountID)
		}
	}
	return &Account{ID: chat.AccountID, Username: chat.Username, DisplayName: chat.DisplayName, ChatType: chat.ChatType}
}
