package zernio

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// Telegram connects through Zernio's own bot instead of an OAuth redirect: the
// workspace makes the bot an admin of a channel or group, then either names
// the chat (direct connect) or sends the bot a one-time code from Telegram.
// Neither call ever sends `purpose`: purpose=notifications makes an account
// that can't publish.

// TelegramChat is a chat Zernio connected, with the account it created.
type TelegramChat struct {
	AccountID   string
	Username    string
	DisplayName string
	ChatID      string
	ChatTitle   string
	// ChatType is channel, group or supergroup.
	ChatType string
}

// TelegramCode is a one-time connect code the user sends to the bot.
type TelegramCode struct {
	Code        string    `json:"code"`
	BotUsername string    `json:"botUsername"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

// Telegram code states.
const (
	TelegramCodePending   = "pending"
	TelegramCodeConnected = "connected"
	TelegramCodeExpired   = "expired"
)

// TelegramCodeStatus is the state of a code; Chat is set once connected.
type TelegramCodeStatus struct {
	Status    string
	ExpiresAt time.Time
	Chat      *TelegramChat
}

type telegramAccount struct {
	ID          string `json:"_id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	ChatType    string `json:"chatType"`
}

// TelegramConnectDirect connects a chat the bot is already an admin of.
// chatID is "@username" or Telegram's numeric id. Zernio answers 400 when the
// bot isn't an admin or can't reach the chat.
func (c *Client) TelegramConnectDirect(ctx context.Context, profileID, chatID string) (*TelegramChat, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	body := map[string]string{"chatId": chatID, "profileId": profileID}
	var resp struct {
		Account telegramAccount `json:"account"`
	}
	if err := c.do(ctx, http.MethodPost, "/connect/telegram", nil, body, &resp); err != nil {
		return nil, err
	}
	if resp.Account.ID == "" {
		return nil, errors.New("zernio: telegram connect returned no account")
	}
	return &TelegramChat{
		AccountID:   resp.Account.ID,
		Username:    resp.Account.Username,
		DisplayName: resp.Account.DisplayName,
		ChatID:      chatID,
		ChatTitle:   resp.Account.DisplayName,
		ChatType:    resp.Account.ChatType,
	}, nil
}

// TelegramConnectCode mints a one-time code (valid 15 minutes) for profileID.
func (c *Client) TelegramConnectCode(ctx context.Context, profileID string) (*TelegramCode, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	var out TelegramCode
	if err := c.do(ctx, http.MethodGet, "/connect/telegram", url.Values{"profileId": {profileID}}, nil, &out); err != nil {
		return nil, err
	}
	if out.Code == "" {
		return nil, errors.New("zernio: telegram connect returned no code")
	}
	return &out, nil
}

// TelegramConnectStatus reports whether the bot has received code yet.
func (c *Client) TelegramConnectStatus(ctx context.Context, code string) (*TelegramCodeStatus, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	var resp struct {
		Status    string          `json:"status"`
		ExpiresAt time.Time       `json:"expiresAt"`
		ChatID    string          `json:"chatId"`
		ChatTitle string          `json:"chatTitle"`
		ChatType  string          `json:"chatType"`
		Account   telegramAccount `json:"account"`
	}
	if err := c.do(ctx, http.MethodPatch, "/connect/telegram", url.Values{"code": {code}}, nil, &resp); err != nil {
		return nil, err
	}
	out := &TelegramCodeStatus{Status: resp.Status, ExpiresAt: resp.ExpiresAt}
	if resp.Status == TelegramCodeConnected {
		out.Chat = &TelegramChat{
			AccountID:   resp.Account.ID,
			Username:    resp.Account.Username,
			DisplayName: resp.Account.DisplayName,
			ChatID:      resp.ChatID,
			ChatTitle:   resp.ChatTitle,
			ChatType:    resp.ChatType,
		}
	}
	return out, nil
}
