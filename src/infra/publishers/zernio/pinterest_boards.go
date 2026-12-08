package zernio

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// PinterestBoard is one board on a connected Pinterest account. Zernio gives no
// cover image, pin count or sections for a board.
type PinterestBoard struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Privacy is lower-cased: public, protected or secret.
	Privacy string `json:"privacy,omitempty"`
	URL     string `json:"url,omitempty"`
}

// Board privacy values, as Ogen stores them.
const (
	BoardPublic    = "public"
	BoardProtected = "protected"
	BoardSecret    = "secret"
)

// ErrBoardNameTaken is returned by CreatePinterestBoard when Pinterest refuses
// the board, which Zernio reports as a 502. A name already used on the account
// is the documented cause.
var ErrBoardNameTaken = errors.New("zernio: pinterest board name already used on this account")

func boardsPath(accountID string) string {
	return "/accounts/" + url.PathEscape(accountID) + "/pinterest-boards"
}

func normalizeBoard(b PinterestBoard) PinterestBoard {
	b.Privacy = strings.ToLower(b.Privacy)
	return b
}

// ListPinterestBoards lists the boards of a connected Pinterest account
// (GET /accounts/{id}/pinterest-boards). A revoked token is a 401 and a missing
// one a 409; both mean the account needs reconnecting.
func (c *Client) ListPinterestBoards(ctx context.Context, accountID string) ([]PinterestBoard, error) {
	if c == nil {
		return nil, errors.New("zernio: client is disabled")
	}
	var resp struct {
		Boards []PinterestBoard `json:"boards"`
	}
	if err := c.do(ctx, http.MethodGet, boardsPath(accountID), nil, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]PinterestBoard, 0, len(resp.Boards))
	for _, b := range resp.Boards {
		if b.ID != "" {
			out = append(out, normalizeBoard(b))
		}
	}
	return out, nil
}

// SetDefaultPinterestBoard sets the board Zernio uses for this account's pins
// when a post names none.
func (c *Client) SetDefaultPinterestBoard(ctx context.Context, accountID string, board PinterestBoard) error {
	if c == nil {
		return errors.New("zernio: client is disabled")
	}
	body := map[string]string{"defaultBoardId": board.ID}
	if board.Name != "" {
		body["defaultBoardName"] = board.Name
	}
	return c.do(ctx, http.MethodPut, boardsPath(accountID), nil, body, nil)
}

// CreatePinterestBoard creates a board on the account. privacy is public,
// protected or secret; empty means public.
func (c *Client) CreatePinterestBoard(ctx context.Context, accountID, name, description, privacy string) (PinterestBoard, error) {
	if c == nil {
		return PinterestBoard{}, errors.New("zernio: client is disabled")
	}
	body := map[string]string{"name": name}
	if description != "" {
		body["description"] = description
	}
	if privacy != "" {
		body["privacy"] = strings.ToUpper(privacy)
	}
	var resp struct {
		Board PinterestBoard `json:"board"`
	}
	if err := c.do(ctx, http.MethodPost, boardsPath(accountID), nil, body, &resp); err != nil {
		if IsStatus(err, http.StatusBadGateway) {
			return PinterestBoard{}, errors.Join(ErrBoardNameTaken, err)
		}
		return PinterestBoard{}, err
	}
	return normalizeBoard(resp.Board), nil
}

// NeedsReconnect reports whether a Pinterest board call failed because the
// account's token is revoked, expired or missing.
func NeedsReconnect(err error) bool {
	return IsStatus(err, http.StatusUnauthorized) || IsStatus(err, http.StatusConflict)
}
