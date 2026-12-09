package pinterestboards

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type fakeClient struct {
	boards     []zernio.PinterestBoard
	listErr    error
	lists      int
	defaultSet string
	created    zernio.PinterestBoard
	createErr  error
}

func (f *fakeClient) ListPinterestBoards(context.Context, string) ([]zernio.PinterestBoard, error) {
	f.lists++
	return f.boards, f.listErr
}

func (f *fakeClient) SetDefaultPinterestBoard(_ context.Context, _ string, b zernio.PinterestBoard) error {
	f.defaultSet = b.ID
	return nil
}

func (f *fakeClient) CreatePinterestBoard(_ context.Context, _, name, _, privacy string) (zernio.PinterestBoard, error) {
	if f.createErr != nil {
		return zernio.PinterestBoard{}, f.createErr
	}
	f.created = zernio.PinterestBoard{ID: "new", Name: name, Privacy: privacy}
	return f.created, nil
}

// fakeRepo is an in-memory SocialAccountBoardRepository for one tenant.
type fakeRepo struct {
	rows map[string][]models.SocialAccountBoard
}

func newFakeRepo() *fakeRepo { return &fakeRepo{rows: map[string][]models.SocialAccountBoard{}} }

func (r *fakeRepo) List(_ context.Context, accountID string) ([]models.SocialAccountBoard, error) {
	out := slices.Clone(r.rows[accountID])
	slices.SortFunc(out, func(a, b models.SocialAccountBoard) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func (r *fakeRepo) Get(_ context.Context, accountID, boardID string) (*models.SocialAccountBoard, error) {
	for _, b := range r.rows[accountID] {
		if b.BoardID == boardID {
			return &b, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (r *fakeRepo) Replace(_ context.Context, accountID string, boards []models.SocialAccountBoard, now time.Time) error {
	old := r.rows[accountID]
	var next []models.SocialAccountBoard
	for _, b := range boards {
		b.RefreshedAt = now
		if i := slices.IndexFunc(old, func(o models.SocialAccountBoard) bool { return o.BoardID == b.BoardID }); i >= 0 {
			b.IsDefault, b.LastUsedAt = old[i].IsDefault, old[i].LastUsedAt
		}
		next = append(next, b)
	}
	r.rows[accountID] = next
	return nil
}

func (r *fakeRepo) Upsert(_ context.Context, b models.SocialAccountBoard) error {
	rows := r.rows[b.SocialAccountID]
	if i := slices.IndexFunc(rows, func(o models.SocialAccountBoard) bool { return o.BoardID == b.BoardID }); i >= 0 {
		b.IsDefault, b.LastUsedAt = rows[i].IsDefault, rows[i].LastUsedAt
		rows[i] = b
		return nil
	}
	r.rows[b.SocialAccountID] = append(rows, b)
	return nil
}

func (r *fakeRepo) SetDefault(_ context.Context, accountID, boardID string) (bool, error) {
	found := false
	for i := range r.rows[accountID] {
		r.rows[accountID][i].IsDefault = r.rows[accountID][i].BoardID == boardID
		found = found || r.rows[accountID][i].IsDefault
	}
	return found, nil
}

func (r *fakeRepo) TouchUsed(context.Context, string, string, time.Time) error { return nil }

func (r *fakeRepo) WithAccountLock(ctx context.Context, _ string, fn func(context.Context, repository.SocialAccountBoardRepository) error) error {
	return fn(ctx, r)
}

var (
	pinAccount = &models.SocialAccount{ID: "acc", Platform: Platform}
	now        = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
)

func newService(c *fakeClient, r *fakeRepo) *Service {
	s := New(c, r)
	s.now = func() time.Time { return now }
	return s
}

func TestListRefreshesWhenEmptyOrStale(t *testing.T) {
	c := &fakeClient{boards: []zernio.PinterestBoard{{ID: "b1", Name: "Recipes"}}}
	r := newFakeRepo()
	s := newService(c, r)

	got, err := s.List(t.Context(), pinAccount, false)
	if err != nil || len(got) != 1 || c.lists != 1 {
		t.Fatalf("first list: %v %v lists=%d", got, err, c.lists)
	}
	if _, err := s.List(t.Context(), pinAccount, false); err != nil || c.lists != 1 {
		t.Fatalf("fresh list refreshed again: lists=%d err=%v", c.lists, err)
	}
	s.now = func() time.Time { return now.Add(StaleAfter + time.Minute) }
	if _, err := s.List(t.Context(), pinAccount, false); err != nil || c.lists != 2 {
		t.Fatalf("stale list not refreshed: lists=%d err=%v", c.lists, err)
	}
	if _, err := s.List(t.Context(), pinAccount, true); err != nil || c.lists != 3 {
		t.Fatalf("refresh=true ignored: lists=%d err=%v", c.lists, err)
	}
}

func TestListRejectsOtherPlatforms(t *testing.T) {
	s := newService(&fakeClient{}, newFakeRepo())
	if _, err := s.List(t.Context(), &models.SocialAccount{ID: "x", Platform: "linkedin"}, false); !errors.Is(err, ErrNotPinterest) {
		t.Errorf("err: %v", err)
	}
}

func TestListMapsReconnect(t *testing.T) {
	s := newService(&fakeClient{listErr: &zernio.APIError{Status: http.StatusUnauthorized}}, newFakeRepo())
	if _, err := s.List(t.Context(), pinAccount, false); !errors.Is(err, ErrReconnect) {
		t.Errorf("err: %v", err)
	}
}

func TestSetDefaultRefreshesForAnUnknownBoard(t *testing.T) {
	c := &fakeClient{boards: []zernio.PinterestBoard{{ID: "b1", Name: "Recipes"}, {ID: "b2", Name: "Baking"}}}
	r := newFakeRepo()
	s := newService(c, r)

	got, err := s.SetDefault(t.Context(), pinAccount, "b2")
	if err != nil {
		t.Fatalf("SetDefault: %v", err)
	}
	if !got.IsDefault || c.defaultSet != "b2" || c.lists != 1 {
		t.Errorf("board %+v, zernio default %q, lists %d", got, c.defaultSet, c.lists)
	}
	if _, err := s.SetDefault(t.Context(), pinAccount, "gone"); !errors.Is(err, ErrBoardNotFound) {
		t.Errorf("unknown board: %v", err)
	}
}

func TestRecordConnectDefaultSurvivesRefresh(t *testing.T) {
	c := &fakeClient{boards: []zernio.PinterestBoard{{ID: "b1", Name: "Recipes"}, {ID: "b2", Name: "Baking"}}}
	r := newFakeRepo()
	s := newService(c, r)

	if err := s.RecordConnectDefault(t.Context(), "acc", zernio.ConnectTarget{ID: "b2", Name: "Baking", Kind: zernio.KindBoard}); err != nil {
		t.Fatalf("RecordConnectDefault: %v", err)
	}
	boards, err := s.List(t.Context(), pinAccount, true)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, b := range boards {
		if b.IsDefault != (b.BoardID == "b2") {
			t.Errorf("board %s default=%v", b.BoardID, b.IsDefault)
		}
	}
}

// A board saved on its own (at connect, or created) doesn't make the list look
// fresh: the next read still fetches the account's other boards.
func TestSingleBoardWritesLeaveTheListStale(t *testing.T) {
	c := &fakeClient{boards: []zernio.PinterestBoard{{ID: "b1", Name: "Recipes"}, {ID: "b2", Name: "Baking"}}}
	s := newService(c, newFakeRepo())
	if err := s.RecordConnectDefault(t.Context(), "acc", zernio.ConnectTarget{ID: "b2", Name: "Baking", Kind: zernio.KindBoard}); err != nil {
		t.Fatal(err)
	}
	boards, err := s.List(t.Context(), pinAccount, false)
	if err != nil || len(boards) != 2 || c.lists != 1 {
		t.Errorf("after connect: %d boards, %d lists, %v", len(boards), c.lists, err)
	}
	if _, err := s.Create(t.Context(), pinAccount, "Spring", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.List(t.Context(), pinAccount, false); err != nil || c.lists != 2 {
		t.Errorf("after create: %d lists, %v", c.lists, err)
	}
}

// A named board missing from the stored list is looked up on Zernio before it
// is called gone.
func TestResolveBoardRefreshesBeforeCallingABoardGone(t *testing.T) {
	c := &fakeClient{boards: []zernio.PinterestBoard{{ID: "b1"}, {ID: "b9"}}}
	r := newFakeRepo()
	r.rows["acc"] = []models.SocialAccountBoard{{SocialAccountID: "acc", BoardID: "b1", IsDefault: true, RefreshedAt: now}}
	s := newService(c, r)

	got, err := s.ResolveBoard(t.Context(), "acc", "b9")
	if err != nil || got.BoardID != "b9" || c.lists != 1 {
		t.Fatalf("b9: %+v %v lists=%d", got, err, c.lists)
	}
	if _, err := s.ResolveBoard(t.Context(), "acc", "gone"); !errors.Is(err, ErrBoardNotFound) {
		t.Errorf("gone: %v", err)
	}
	if got, err := s.ResolveBoard(t.Context(), "acc", ""); err != nil || got.BoardID != "b1" {
		t.Errorf("default: %+v %v", got, err)
	}

	// Every board deleted on Pinterest: the fresh, empty list is believed,
	// also on the next resolve, when nothing is stored any more.
	c.boards = nil
	if _, err := s.ResolveBoard(t.Context(), "acc", "b7"); !errors.Is(err, ErrBoardNotFound) {
		t.Errorf("all boards gone: %v", err)
	}
	if _, err := s.ResolveBoard(t.Context(), "acc", "b7"); !errors.Is(err, ErrBoardNotFound) {
		t.Errorf("all boards gone, list empty: %v", err)
	}
}

func TestCreateStoresTheBoard(t *testing.T) {
	c := &fakeClient{}
	r := newFakeRepo()
	s := newService(c, r)
	got, err := s.Create(t.Context(), pinAccount, "Spring salads", "", zernio.BoardSecret)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if stored, err := r.Get(t.Context(), "acc", got.BoardID); err != nil || stored.Name != "Spring salads" {
		t.Errorf("stored: %+v %v", stored, err)
	}

	c.createErr = errors.Join(zernio.ErrBoardNameTaken, &zernio.APIError{Status: http.StatusBadGateway})
	if _, err := s.Create(t.Context(), pinAccount, "Recipes", "", ""); !errors.Is(err, ErrBoardNameTaken) {
		t.Errorf("duplicate: %v", err)
	}
}
