package repository

import (
	"context"
	"fmt"
	"slices"

	"github.com/ogen-app/ogen/src/domain/models"
)

// pieceSummaries returns the set of each of posts that is in one, by post id.
// Members are the whole set, whatever filter loaded posts. It costs one query
// when any post is in a set and none otherwise.
func (r *postRepository) pieceSummaries(ctx context.Context, posts []models.Post) (map[string]*models.PieceSummary, error) {
	out := map[string]*models.PieceSummary{}
	pieceIDs := collectIDsPtr(posts, func(p models.Post) *string { return p.PieceID })
	if len(pieceIDs) == 0 {
		return out, nil
	}
	rowsByPiece, err := pieceMembers(ctx, r.db, pieceIDs)
	if err != nil {
		return nil, fmt.Errorf("read posts' sets: %w", err)
	}

	type piece struct {
		original string
		ready    int
		members  []models.PieceMember
	}
	pieces := make(map[string]*piece, len(rowsByPiece))
	for id, rows := range rowsByPiece {
		pc := &piece{original: rows[0].OriginalPostID, members: make([]models.PieceMember, len(rows))}
		for i, row := range rows {
			pc.members[i] = models.PieceMember{
				PostID: row.PostID, PlatformID: row.PlatformID, SocialAccountID: row.SocialAccountID,
				PostType: row.PostType, Status: row.Status, ScheduledAt: row.ScheduledAt,
			}
			if row.Status.CountsAsReady() {
				pc.ready++
			}
		}
		pieces[id] = pc
	}

	for _, p := range posts {
		if p.PieceID == nil {
			continue
		}
		pc, ok := pieces[*p.PieceID]
		// A post that moved campaign is not a member of its old set.
		if !ok || !slices.ContainsFunc(pc.members, func(m models.PieceMember) bool { return m.PostID == p.ID }) {
			continue
		}
		out[p.ID] = &models.PieceSummary{
			ID: *p.PieceID, OriginalPostID: pc.original, IsOriginal: p.ID == pc.original,
			Size: len(pc.members), Ready: pc.ready, Members: pc.members,
		}
	}
	return out, nil
}
