// Package drift keeps a set's adaptations in step with its original. An
// adaptation records the version of the original it was made from
// (posts.adapted_from_version_id); once the original's text moves on it is
// behind the original. Drift shows what changed, writes a proposal carrying
// only that change into the adaptation, and records that an adaptation is
// kept as it is. Nothing is rewritten on its own, and a published post is
// never touched.
package drift

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

var (
	// ErrPostNotFound and ErrNotInPiece are the set's own.
	ErrPostNotFound = piece.ErrPostNotFound
	ErrNotInPiece   = piece.ErrNotInPiece
	// ErrNotBehind is returned when the adaptation is in step with its
	// original: its base holds the original's text, it is not tracked, or
	// it is the original.
	ErrNotBehind = errors.New("the post is in step with its original")
	// ErrIsOriginal is returned for the set's original, which has no
	// original to be behind.
	ErrIsOriginal = errors.New("the post is its set's original")
	// ErrPublished is returned for a published post, which is never changed.
	ErrPublished = errors.New("the post is published")
	// ErrScheduled is returned for a scheduled post, whose text is locked
	// until it is unscheduled.
	ErrScheduled = errors.New("the post is scheduled; unschedule it to change its text")
	// ErrVersionNotOfOriginal is returned for a caught-up version that isn't
	// one of the post's current original.
	ErrVersionNotOfOriginal = errors.New("the version is not one of the post's original")
	// ErrCarrierUnavailable is returned by CarryOver without a writer.
	ErrCarrierUnavailable = errors.New("carrying a change over is not available")
	// ErrWriterFailed marks a carry-over whose writer failed; the writer's
	// error is wrapped with it.
	ErrWriterFailed = errors.New("the writer failed")
	// ErrEditedSince is returned when a carried-over proposal is saved over
	// an adaptation whose text changed since the proposal was written.
	ErrEditedSince = errors.New("the post was edited since the change was written")
)

// Carrier writes the changes of the original into adaptation postID, in its
// own wording, and returns the post's whole new text. It saves nothing.
type Carrier func(ctx context.Context, postID string, changes []textdiff.Change) (string, error)

// Service reads and records adaptations' drift. Construct with New.
type Service struct {
	db        *bun.DB
	platforms repository.PlatformRepository
	carrier   Carrier
}

// New wires a Service.
func New(db *bun.DB, platforms repository.PlatformRepository) *Service {
	return &Service{db: db, platforms: platforms}
}

// WithCarrier enables CarryOver.
func (s *Service) WithCarrier(c Carrier) *Service {
	s.carrier = c
	return s
}

// Rebase brings every member of set pieceID in step with its original's
// current text, inside the caller's transaction: each records a version
// holding it, and the original records none. A change of original (make
// original, hand-over on delete, the original leaving) runs it, so nothing is
// behind right after. It is the piece service's RebaseFunc.
func Rebase(ctx context.Context, tx bun.Tx, pieceID, actor string) error {
	return piece.RebaseToOriginal(ctx, tx, pieceID, actor)
}

// state is an adaptation as drift reads it: the post, its set's original and
// the version of the original it was made from (nil when not tracked).
// changedBy is the member who last changed the original's text, read with
// it (see read); lockState leaves it nil.
type state struct {
	post      *models.Post
	original  *models.Post
	from      *models.PostVersion
	changedBy *models.ChangedBy
}

// behind reports whether the post is behind its original.
func (st *state) behind() bool {
	return st.post.ID != st.original.ID && st.post.Status != models.PostStatusPublished &&
		st.from != nil && st.from.Content != st.original.Content
}

// read loads postID's drift state on db.
func read(ctx context.Context, db bun.IDB, postID string) (*state, error) {
	post := new(models.Post)
	err := db.NewSelect().Model(post).Where("po.id = ?", postID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPostNotFound
	}
	if err != nil {
		return nil, err
	}
	if post.PieceID == nil {
		return nil, ErrNotInPiece
	}
	// The text and its author in one statement, so a save landing between
	// them can't credit its member with this text's change. The author is
	// looked up among the original's workspace's members: nobody when none is
	// recorded or they were removed since.
	var row struct {
		ID      string         `bun:"id"`
		Content string         `bun:"content"`
		ByID    sql.NullString `bun:"by_id"`
		ByName  sql.NullString `bun:"by_name"`
		ByEmail sql.NullString `bun:"by_email"`
	}
	err = db.NewSelect().Model((*models.Post)(nil)).
		ColumnExpr("po.id, po.content, u.id AS by_id, u.name AS by_name, u.email AS by_email").
		Join("LEFT JOIN users AS u ON u.id = po.content_changed_by AND u.tenant_id = po.tenant_id").
		Where("po.id = (SELECT pc.original_post_id FROM content_pieces AS pc WHERE pc.id = ? AND pc.tenant_id = po.tenant_id)", *post.PieceID).
		Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotInPiece
	}
	if err != nil {
		return nil, fmt.Errorf("read the original: %w", err)
	}
	original := &models.Post{ID: row.ID, Content: row.Content}
	st := &state{post: post, original: original}
	if row.ByID.Valid {
		st.changedBy = &models.ChangedBy{UserID: row.ByID.String, Name: cmp.Or(row.ByName.String, row.ByEmail.String)}
	}
	if post.AdaptedFromVersionID != nil {
		if st.from, err = versionOf(ctx, db, *post.AdaptedFromVersionID, original.ID); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// lockState locks postID's set in tx (see piece.LockPost) and reads its drift
// state from the locked rows.
func lockState(ctx context.Context, tx bun.Tx, postID string) (*state, error) {
	set, err := piece.LockPost(ctx, tx, postID)
	if err != nil {
		return nil, err
	}
	if set.Piece == nil {
		return nil, ErrNotInPiece
	}
	i := slices.IndexFunc(set.Members, func(m models.Post) bool { return m.ID == set.Piece.OriginalPostID })
	if i < 0 {
		return nil, ErrNotInPiece
	}
	st := &state{post: set.Post, original: &set.Members[i]}
	if st.post.AdaptedFromVersionID != nil {
		if st.from, err = versionOf(ctx, tx, *st.post.AdaptedFromVersionID, st.original.ID); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// RecordCaughtUpTx records adaptation postID in step with versionID of its
// original, in an edit's transaction tx: under its set's lock, so a change of
// original landing first is seen, versionID must be a version of the
// current original (any of them, so an undo can put an earlier base back).
func (s *Service) RecordCaughtUpTx(ctx context.Context, tx bun.Tx, postID, versionID string) error {
	st, err := lockState(ctx, tx, postID)
	if errors.Is(err, ErrNotInPiece) {
		return ErrVersionNotOfOriginal
	}
	if err != nil {
		return err
	}
	if st.post.ID == st.original.ID {
		return ErrVersionNotOfOriginal
	}
	v, err := versionOf(ctx, tx, versionID, st.original.ID)
	if err != nil {
		return err
	}
	if v == nil {
		return ErrVersionNotOfOriginal
	}
	_, err = tx.NewUpdate().Model((*models.Post)(nil)).
		Set("adapted_from_version_id = ?", versionID).
		Where("po.id = ?", postID).
		Exec(ctx)
	return err
}

// versionOf is version id when it is one of post postID's; nil otherwise.
func versionOf(ctx context.Context, db bun.IDB, id, postID string) (*models.PostVersion, error) {
	v := new(models.PostVersion)
	err := db.NewSelect().Model(v).Where("pv.id = ? AND pv.post_id = ?", id, postID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the version: %w", err)
	}
	return v, nil
}

// Diff is what changed in the original since an adaptation's version.
type Diff struct {
	FromVersionID string
	// ToVersionID is the original's latest version when it holds the
	// original's current text; nil otherwise (a read never saves one).
	ToVersionID *string
	// ChangedBy is the member who last changed the original's text; nil
	// when none is recorded or they are no longer a member. Count is unused.
	ChangedBy *models.ChangedBy
	Changes   []Change
}

// Change is a run of the original's lines that changed, with the paragraph
// of the original's current text it starts at.
type Change struct {
	textdiff.Change
	// Paragraph is the 1-based paragraph, a run of non-blank lines, where
	// the run's new lines start; nil for lines removed and for the one
	// change of the whole past textdiff.MaxLines.
	Paragraph *int
}

// Diff shows every change of the original's text since the version
// adaptation postID was made from. It writes nothing.
func (s *Service) Diff(ctx context.Context, postID string) (*Diff, error) {
	st, err := read(ctx, s.db, postID)
	if err != nil {
		return nil, err
	}
	if !st.behind() {
		return nil, ErrNotBehind
	}
	d := &Diff{FromVersionID: st.from.ID, ChangedBy: st.changedBy}
	current := strings.Split(st.original.Content, "\n")
	for _, ch := range textdiff.Lines(st.from.Content, st.original.Content) {
		c := Change{Change: ch}
		if len(ch.After) > 0 {
			c.Paragraph = paragraphAt(current, ch.At)
		}
		d.Changes = append(d.Changes, c)
	}
	var latest models.PostVersion
	err = s.db.NewSelect().Model(&latest).
		Column("pv.id", "pv.content").
		Where("pv.post_id = ?", st.original.ID).
		OrderExpr("pv.version_number DESC").
		Limit(1).
		Scan(ctx)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("read the original's latest version: %w", err)
	case latest.Content == st.original.Content:
		d.ToVersionID = &latest.ID
	}
	return d, nil
}

// paragraphAt is the 1-based paragraph of lines, a run of non-blank lines,
// that line at starts; from a blank line, the paragraph after it. nil when
// at is out of range or no non-blank line follows.
func paragraphAt(lines []string, at int) *int {
	if at < 0 || at >= len(lines) {
		return nil
	}
	n := 0
	for i, line := range lines {
		if blank(line) {
			continue
		}
		if i == 0 || blank(lines[i-1]) {
			n++
		}
		if i >= at {
			return &n
		}
	}
	return nil
}

func blank(line string) bool { return strings.TrimSpace(line) == "" }

// Keep records that adaptation postID stays as it is: it is in step with
// the original's current text from now on. A post that isn't behind is
// refused with ErrNotBehind, as a carry-over is.
func (s *Service) Keep(ctx context.Context, postID, actor string) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		st, err := lockState(ctx, tx, postID)
		if err != nil {
			return err
		}
		switch {
		case st.post.ID == st.original.ID:
			return ErrIsOriginal
		case st.post.Status == models.PostStatusPublished:
			return ErrPublished
		case !st.behind():
			return ErrNotBehind
		}
		versionID, err := piece.Snapshot(ctx, tx, st.original.ID, actor)
		if err != nil {
			return err
		}
		_, err = tx.NewUpdate().Model((*models.Post)(nil)).
			Set("adapted_from_version_id = ?", versionID).
			Where("po.id = ?", postID).
			Exec(ctx)
		return err
	})
}

// ValidateCaughtUp checks that versionID is a version of post postID's
// current original, any of them, so an undo can put an earlier base back.
func (s *Service) ValidateCaughtUp(ctx context.Context, postID, versionID string) error {
	st, err := read(ctx, s.db, postID)
	if errors.Is(err, ErrNotInPiece) {
		return ErrVersionNotOfOriginal
	}
	if err != nil {
		return err
	}
	if st.post.ID == st.original.ID {
		return ErrVersionNotOfOriginal
	}
	v, err := versionOf(ctx, s.db, versionID, st.original.ID)
	if err != nil {
		return err
	}
	if v == nil {
		return ErrVersionNotOfOriginal
	}
	return nil
}

// Proposal is an adaptation's text with the original's change carried over,
// not saved. Saving it with ToVersionID as the caught-up version marks the
// post in step. Base is the adaptation's text it was written from.
type Proposal struct {
	Base    string
	Content string
	// ThreadSegments are Content's posts for a thread; nil for a single post.
	ThreadSegments models.ThreadSegments
	FromVersionID  string
	ToVersionID    string
}

// CarryOver has the writer carry the original's change since adaptation
// postID's version into it, in its own wording, and returns the proposal. It
// saves only the version of the original's text the proposal is in step
// with, never the post.
func (s *Service) CarryOver(ctx context.Context, postID, actor string) (*Proposal, error) {
	// The original's text, the version saved of it and the change the writer
	// is given are read under the set's lock, so they are the same text.
	var st *state
	var toVersionID string
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		if st, err = lockState(ctx, tx, postID); err != nil {
			return err
		}
		switch {
		case st.post.Status == models.PostStatusPublished:
			return ErrPublished
		case st.post.Status == models.PostStatusScheduled:
			return ErrScheduled
		case !st.behind():
			return ErrNotBehind
		case s.carrier == nil:
			return ErrCarrierUnavailable
		}
		toVersionID, err = piece.Snapshot(ctx, tx, st.original.ID, actor)
		return err
	})
	if err != nil {
		return nil, err
	}
	content, err := s.carrier(ctx, postID, textdiff.Lines(st.from.Content, st.original.Content))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWriterFailed, err)
	}
	p := &Proposal{Base: st.post.Content, Content: content, FromVersionID: st.from.ID, ToVersionID: toVersionID}
	if st.post.IsThread() {
		if p.ThreadSegments, err = s.segments(ctx, st.post, content); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// segments splits content into post's thread posts with its platform's
// limit.
func (s *Service) segments(ctx context.Context, post *models.Post, content string) (models.ThreadSegments, error) {
	var platform *models.Platform
	if post.PlatformID != "" && s.platforms != nil {
		p, err := s.platforms.GetByID(ctx, post.PlatformID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		platform = p
	}
	draft := *post
	draft.Content = content
	update.ApplyThreadSegments(&draft, update.ThreadLimitOf(platform))
	return draft.ThreadSegments, nil
}

// ApplyCarryOver saves a carried-over proposal: content becomes adaptation
// postID's text, saved as a version noted PostVersionNoteCarriedOver, and
// toVersionID its version of the original, in one transaction. baseDigest,
// when set, is the piece.TextDigest of the text the proposal was written
// from: an adaptation edited since is left alone (ErrEditedSince). It
// returns the number of the version saved.
func (s *Service) ApplyCarryOver(ctx context.Context, postID, content, toVersionID, baseDigest, actor string) (int, error) {
	var number int
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		set, err := piece.LockPost(ctx, tx, postID)
		if err != nil {
			return err
		}
		post := set.Post
		switch {
		case set.Piece == nil:
			return ErrNotInPiece
		case set.Piece.OriginalPostID == postID:
			return ErrIsOriginal
		case post.Status == models.PostStatusPublished:
			return ErrPublished
		case post.Status == models.PostStatusScheduled:
			return ErrScheduled
		case baseDigest != "" && piece.TextDigest(post.Content) != baseDigest:
			return ErrEditedSince
		}
		if v, err := versionOf(ctx, tx, toVersionID, set.Piece.OriginalPostID); err != nil {
			return err
		} else if v == nil {
			return ErrVersionNotOfOriginal
		}
		if post.IsThread() {
			if post.ThreadSegments, err = s.segments(ctx, post, content); err != nil {
				return err
			}
		}
		post.Content = content
		post.Status = post.Status.WithBody(content)
		post.AdaptedFromVersionID = &toVersionID
		post.MarkEdited(ctx)
		if _, err := tx.NewUpdate().Model(post).
			Column("content", "thread_segments", "status", "adapted_from_version_id", "updated_at", "updated_by").
			WherePK().
			Exec(ctx); err != nil {
			return fmt.Errorf("save the carried-over text: %w", err)
		}
		var latest int
		if err := tx.NewSelect().Model((*models.PostVersion)(nil)).
			ColumnExpr("COALESCE(MAX(pv.version_number), 0)").
			Where("pv.post_id = ?", postID).
			Scan(ctx, &latest); err != nil {
			return err
		}
		id, err := models.NewID()
		if err != nil {
			return err
		}
		number = latest + 1
		_, err = tx.NewInsert().Model(&models.PostVersion{
			ID: id, PostID: postID, VersionNumber: number, Content: content,
			Note: models.PostVersionNoteCarriedOver, Creator: models.PostVersionCreatorAssistant, CreatedBy: actor,
		}).Exec(ctx)
		return err
	})
	if err != nil {
		return 0, err
	}
	return number, nil
}
