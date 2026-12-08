package models

import (
	"time"

	"github.com/uptrace/bun"
)

// TelegramPendingChat is the chat a Telegram connect reported for an account
// the sync worker hasn't mirrored yet. Zernio's account list doesn't carry the
// chat type, so the worker copies it onto the account once it exists.
type TelegramPendingChat struct {
	bun.BaseModel `bun:"table:telegram_pending_chats,alias:tpc" swaggerignore:"true"`
	TenantScoped

	AccountID string    `bun:"account_id,pk"`
	ChatType  string    `bun:"chat_type,notnull"`
	ChatID    string    `bun:"chat_id,notnull"`
	CreatedAt time.Time `bun:"created_at,notnull,default:current_timestamp"`
}
