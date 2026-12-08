// Package pinterestboards keeps Ogen's copy of each Pinterest account's boards
// in step with Zernio, and owns the account's default board, which Zernio can
// set but never reports.
package pinterestboards

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// Platform is the Zernio slug of Pinterest.
const Platform = "pinterest"

// StaleAfter is how old the stored board list may get before a read refreshes
// it from Zernio.
const StaleAfter = 15 * time.Minute

var (
	// ErrNotPinterest: the account isn't a Pinterest account.
	ErrNotPinterest = errors.New("pinterestboards: not a pinterest account")
	// ErrReconnect: Pinterest's token for the account is revoked or missing.
	ErrReconnect = errors.New("pinterestboards: account needs reconnecting")
	// ErrBoardNotFound: the board isn't on the account (any more).
	ErrBoardNotFound = errors.New("pinterestboards: board not found")
	// ErrBoardNameTaken: Pinterest refused a new board, as it does for a
	// name the account already uses.
	ErrBoardNameTaken = errors.New("pinterestboards: board name already used")
)

// Client is the part of the Zernio client the service uses.
type Client interface {
	ListPinterestBoards(ctx context.Context, accountID string) ([]zernio.PinterestBoard, error)
	SetDefaultPinterestBoard(ctx context.Context, accountID string, board zernio.PinterestBoard) error
	CreatePinterestBoard(ctx context.Context, accountID, name, description, privacy string) (zernio.PinterestBoard, error)
}

// Service reads and changes a Pinterest account's boards.
type Service struct {
	client Client
	boards repository.SocialAccountBoardRepository
	now    func() time.Time
}

func New(client Client, boards repository.SocialAccountBoardRepository) *Service {
	return &Service{client: client, boards: boards, now: func() time.Time { return time.Now().UTC() }}
}

// NewFromZernio is New for a Zernio client that may be nil (the integration
// off): a nil client leaves the service reading Ogen's stored boards only.
func NewFromZernio(c *zernio.Client, boards repository.SocialAccountBoardRepository) *Service {
	if c == nil {
		return New(nil, boards)
	}
	return New(c, boards)
}

// List returns the account's boards, refreshing them from Zernio first when
// refresh is set, nothing is stored yet, or the stored list is stale.
func (s *Service) List(ctx context.Context, account *models.SocialAccount, refresh bool) ([]models.SocialAccountBoard, error) {
	if account.Platform != Platform {
		return nil, ErrNotPinterest
	}
	stored, err := s.boards.List(ctx, account.ID)
	if err != nil {
		return nil, err
	}
	if !refresh && !stale(stored, s.now()) {
		return stored, nil
	}
	if err := s.Refresh(ctx, account.ID); err != nil {
		return nil, err
	}
	return s.boards.List(ctx, account.ID)
}

// stale reports whether the list needs a refresh: it is empty, or its oldest
// row is older than StaleAfter.
func stale(boards []models.SocialAccountBoard, now time.Time) bool {
	if len(boards) == 0 {
		return true
	}
	for _, b := range boards {
		if now.Sub(b.RefreshedAt) > StaleAfter {
			return true
		}
	}
	return false
}

// Refresh replaces the stored boards with Zernio's current list.
func (s *Service) Refresh(ctx context.Context, accountID string) error {
	remote, err := s.client.ListPinterestBoards(ctx, accountID)
	if err != nil {
		return mapErr(err)
	}
	rows := make([]models.SocialAccountBoard, 0, len(remote))
	for _, b := range remote {
		rows = append(rows, fromZernio(accountID, b))
	}
	return s.boards.Replace(ctx, accountID, rows, s.now())
}

// SetDefault makes boardID the account's default board, on Zernio and here.
// The two writes run under the account's lock, so concurrent changes land in
// the same order on both sides.
func (s *Service) SetDefault(ctx context.Context, account *models.SocialAccount, boardID string) (*models.SocialAccountBoard, error) {
	board, err := s.find(ctx, account, boardID)
	if err != nil {
		return nil, err
	}
	err = s.boards.WithAccountLock(ctx, account.ID, func(ctx context.Context, locked repository.SocialAccountBoardRepository) error {
		if err := s.client.SetDefaultPinterestBoard(ctx, account.ID, zernio.PinterestBoard{ID: board.BoardID, Name: board.Name}); err != nil {
			return mapErr(err)
		}
		_, err := locked.SetDefault(ctx, account.ID, board.BoardID)
		return err
	})
	if err != nil {
		return nil, err
	}
	board.IsDefault = true
	return board, nil
}

// find returns a stored board, refreshing the list once when it isn't there.
func (s *Service) find(ctx context.Context, account *models.SocialAccount, boardID string) (*models.SocialAccountBoard, error) {
	if account.Platform != Platform {
		return nil, ErrNotPinterest
	}
	board, err := s.boards.Get(ctx, account.ID, boardID)
	if err == nil {
		return board, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err := s.Refresh(ctx, account.ID); err != nil {
		return nil, err
	}
	board, err = s.boards.Get(ctx, account.ID, boardID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBoardNotFound
	}
	return board, err
}

// Create makes a new board on the account and stores it.
func (s *Service) Create(ctx context.Context, account *models.SocialAccount, name, description, privacy string) (*models.SocialAccountBoard, error) {
	if account.Platform != Platform {
		return nil, ErrNotPinterest
	}
	created, err := s.client.CreatePinterestBoard(ctx, account.ID, name, description, privacy)
	if err != nil {
		return nil, mapErr(err)
	}
	// Stored as unlisted: one new board says nothing about the rest of the
	// list, so it mustn't make the list look fresh.
	row := fromZernio(account.ID, created)
	if err := s.boards.Upsert(ctx, row); err != nil {
		return nil, err
	}
	return &row, nil
}

// RecordConnectDefault stores the board picked at connect as the account's
// default. The account itself may not be mirrored yet. The board is stored as
// unlisted, so the first read still fetches the account's other boards.
func (s *Service) RecordConnectDefault(ctx context.Context, accountID string, target zernio.ConnectTarget) error {
	row := models.SocialAccountBoard{
		SocialAccountID: accountID,
		BoardID:         target.ID,
		Name:            target.Name,
		Description:     target.Description,
		Privacy:         target.Privacy,
	}
	if err := s.boards.Upsert(ctx, row); err != nil {
		return err
	}
	_, err := s.boards.SetDefault(ctx, accountID, target.ID)
	return err
}

// NamedBoard is the board a pin names for accountID: its own, else its
// campaign's default for the account (the campaign must be hydrated), else "".
func NamedBoard(post *models.Post, accountID string) string {
	if id := post.PlatformOptions.PinterestBoardID(); id != "" {
		return id
	}
	return post.Campaign.PlatformOptions(post.PlatformID).DefaultBoards[accountID]
}

// ErrNoBoard: a pin names no board and its account has no default board.
var ErrNoBoard = errors.New("pinterestboards: no board chosen and no default board")

// Resolve picks the board a pin publishes to: named (the post's board, else
// the campaign's default for the account), else the account's default board.
// It reads Ogen's stored boards only. A named board that isn't stored while
// other boards are is gone from Pinterest (ErrBoardNotFound); when nothing is
// stored yet the named board is trusted.
func Resolve(ctx context.Context, boards repository.SocialAccountBoardRepository, accountID, named string) (*models.SocialAccountBoard, error) {
	stored, err := boards.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return pick(stored, accountID, named, false)
}

// pick finds the board in stored. listed says stored is Zernio's current
// list, so a named board missing from it is gone even when the list is empty.
func pick(stored []models.SocialAccountBoard, accountID, named string, listed bool) (*models.SocialAccountBoard, error) {
	for _, b := range stored {
		if named == "" && b.IsDefault || named != "" && b.BoardID == named {
			return &b, nil
		}
	}
	switch {
	case named == "":
		return nil, ErrNoBoard
	case len(stored) == 0 && !listed:
		return &models.SocialAccountBoard{SocialAccountID: accountID, BoardID: named}, nil
	default:
		return nil, ErrBoardNotFound
	}
}

// ResolveBoard is Resolve with Zernio's word on a named board Ogen doesn't
// have stored: the stored list may be partial, old or empty, so the board is
// looked up once, and a fresh list without it means it is gone.
func (s *Service) ResolveBoard(ctx context.Context, accountID, named string) (*models.SocialAccountBoard, error) {
	stored, err := s.boards.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	board, err := pick(stored, accountID, named, false)
	// Only a named board that isn't in the stored list (or an empty one) is
	// worth asking Zernio about; without a client the stored list decides.
	if named == "" || s.client == nil || slices.ContainsFunc(stored, func(b models.SocialAccountBoard) bool { return b.BoardID == named }) {
		return board, err
	}
	if err := s.Refresh(ctx, accountID); err != nil {
		return nil, err
	}
	stored, err = s.boards.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return pick(stored, accountID, named, true)
}

func fromZernio(accountID string, b zernio.PinterestBoard) models.SocialAccountBoard {
	return models.SocialAccountBoard{
		SocialAccountID: accountID,
		BoardID:         b.ID,
		Name:            b.Name,
		Description:     b.Description,
		Privacy:         b.Privacy,
		URL:             b.URL,
	}
}

func mapErr(err error) error {
	switch {
	case errors.Is(err, zernio.ErrBoardNameTaken):
		return errors.Join(ErrBoardNameTaken, err)
	case zernio.NeedsReconnect(err):
		return errors.Join(ErrReconnect, err)
	}
	return err
}
