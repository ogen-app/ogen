package repository

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// TelegramChatRepository records what only Telegram accounts carry: the chat
// they post to, and why publishing to it stopped working. Every call is scoped
// to the tenant in ctx by the TenantScoped hook.
type TelegramChatRepository interface {
	// SetTelegramChat stores the chat type and id Zernio reported at connect
	// and clears any publish issue (a re-connect proves the bot is back). It
	// reports whether the active row exists.
	SetTelegramChat(ctx context.Context, id, chatType, chatID string) (bool, error)
	// SetPublishIssue records issue on the account unless it already carries
	// one, and reports whether it was newly set (the start of an episode).
	SetPublishIssue(ctx context.Context, id, issue string, at time.Time) (bool, error)
	// ClearPublishIssue removes the account's publish issue.
	ClearPublishIssue(ctx context.Context, id string) error
	// RememberChat keeps the chat a connect reported until the account is
	// mirrored, and stores it on the account at once when it already is
	// (a re-connect).
	RememberChat(ctx context.Context, id, chatType, chatID string) error
	// ApplyPendingChats copies the remembered chats onto the mirrored
	// accounts and forgets them.
	ApplyPendingChats(ctx context.Context) error
}

type telegramChatRepository struct {
	db *bun.DB
}

// NewTelegramChatRepository returns the Bun-backed TelegramChatRepository.
func NewTelegramChatRepository(db *bun.DB) TelegramChatRepository {
	return &telegramChatRepository{db: db}
}

func (r *telegramChatRepository) SetTelegramChat(ctx context.Context, id, chatType, chatID string) (bool, error) {
	res, err := r.db.NewUpdate().Model((*models.SocialAccount)(nil)).
		Set("chat_type = NULLIF(?, '')", chatType).
		Set("chat_id = NULLIF(?, '')", chatID).
		Set("publish_issue = NULL").
		Set("publish_issue_at = NULL").
		Where("id = ?", id).
		Where("deleted_at IS NULL").
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (r *telegramChatRepository) SetPublishIssue(ctx context.Context, id, issue string, at time.Time) (bool, error) {
	res, err := r.db.NewUpdate().Model((*models.SocialAccount)(nil)).
		Set("publish_issue = ?", issue).
		Set("publish_issue_at = ?", at).
		Where("id = ?", id).
		Where("deleted_at IS NULL").
		Where("publish_issue IS NULL").
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (r *telegramChatRepository) ClearPublishIssue(ctx context.Context, id string) error {
	_, err := r.db.NewUpdate().Model((*models.SocialAccount)(nil)).
		Set("publish_issue = NULL").
		Set("publish_issue_at = NULL").
		Where("id = ?", id).
		Where("publish_issue IS NOT NULL").
		Exec(ctx)
	return err
}

func (r *telegramChatRepository) RememberChat(ctx context.Context, id, chatType, chatID string) error {
	found, err := r.SetTelegramChat(ctx, id, chatType, chatID)
	if err != nil || found {
		return err
	}
	_, err = r.db.NewInsert().Model(&models.TelegramPendingChat{AccountID: id, ChatType: chatType, ChatID: chatID}).
		On("CONFLICT (account_id) DO UPDATE").
		Set("chat_type = EXCLUDED.chat_type").
		Set("chat_id = EXCLUDED.chat_id").
		Set("created_at = now()").
		Exec(ctx)
	return err
}

func (r *telegramChatRepository) ApplyPendingChats(ctx context.Context) error {
	var pending []models.TelegramPendingChat
	if err := r.db.NewSelect().Model(&pending).Scan(ctx); err != nil || len(pending) == 0 {
		return err
	}
	for _, p := range pending {
		found, err := r.SetTelegramChat(ctx, p.AccountID, p.ChatType, p.ChatID)
		if err != nil {
			return err
		}
		if !found {
			continue // not mirrored yet; the next sync applies it
		}
		if _, err := r.db.NewDelete().Model((*models.TelegramPendingChat)(nil)).
			Where("account_id = ?", p.AccountID).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}
