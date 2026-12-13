package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func newFeedback(account string, typ models.FeedbackType) *models.Feedback {
	return &models.Feedback{
		AccountID: account,
		UserID:    new("u-" + account),
		Type:      typ,
		Source:    models.FeedbackSourceForm,
		Message:   "message from " + account,
		Status:    models.FeedbackStatusNew,
	}
}

func seedFeedbackAttachment(t *testing.T, db *bun.DB, ctx context.Context, id, account string) {
	t.Helper()
	a := &models.FeedbackAttachment{
		ID: id, AccountID: account, Kind: models.FeedbackAttachmentImage,
		Name: id + ".png", MimeType: "image/png", SizeBytes: 10, S3Key: "feedback/" + id + "/x.png",
	}
	if _, err := db.NewInsert().Model(a).Exec(ctx); err != nil {
		t.Fatalf("seed attachment %s: %v", id, err)
	}
}

func mustCreateFeedback(t *testing.T, repo repository.FeedbackRepository, ctx context.Context, f *models.Feedback, atts ...string) {
	t.Helper()
	if err := repo.Create(ctx, f, atts); err != nil {
		t.Fatalf("create feedback: %v", err)
	}
}

func TestFeedbackCreateNumbersAndBindsAttachments(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	seedFeedbackAttachment(t, db, ctx, "att1", "a1")
	seedFeedbackAttachment(t, db, ctx, "att2", "a1")

	first := newFeedback("a1", models.FeedbackTypeBug)
	mustCreateFeedback(t, repo, ctx, first, "att1", "att2", "att1")
	second := newFeedback("a1", models.FeedbackTypeIdea)
	mustCreateFeedback(t, repo, ctx, second)

	if first.ID == "" || first.Number == 0 || second.Number <= first.Number {
		t.Fatalf("numbers %d, %d", first.Number, second.Number)
	}
	if first.CreatedAt.IsZero() || !first.ActivityAt.Equal(first.CreatedAt) {
		t.Errorf("timestamps: created %v activity %v", first.CreatedAt, first.ActivityAt)
	}
	atts, err := repo.Attachments(ctx, first.ID)
	if err != nil || len(atts) != 2 {
		t.Fatalf("attachments = %d, %v", len(atts), err)
	}
}

func TestFeedbackCreateRefusesAnUnavailableAttachment(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	seedFeedbackAttachment(t, db, ctx, "mine", "a1")
	seedFeedbackAttachment(t, db, ctx, "theirs", "a2")
	seedFeedbackAttachment(t, db, tctx("t2"), "other-ws", "a1")
	seedFeedbackAttachment(t, db, ctx, "purged", "a1")
	if _, err := db.NewUpdate().Model((*models.FeedbackAttachment)(nil)).Set("purged_at = now()").
		Where("fba.id = 'purged'").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	mustCreateFeedback(t, repo, ctx, newFeedback("a1", models.FeedbackTypeBug), "mine")

	for _, ids := range [][]string{{"mine"}, {"theirs"}, {"other-ws"}, {"purged"}, {"missing"}} {
		f := newFeedback("a1", models.FeedbackTypeBug)
		if err := repo.Create(ctx, f, ids); !errors.Is(err, repository.ErrFeedbackAttachmentInvalid) {
			t.Errorf("%v: err = %v", ids, err)
		}
		if _, err := repo.GetMine(ctx, f.ID, "a1"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%v: the item was kept: %v", ids, err)
		}
	}
}

func TestFeedbackListMineScopesPagesAndCountsReplies(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")

	var mine []*models.Feedback
	for range 3 {
		f := newFeedback("a1", models.FeedbackTypeBug)
		mustCreateFeedback(t, repo, ctx, f)
		mine = append(mine, f)
	}
	mustCreateFeedback(t, repo, ctx, newFeedback("a2", models.FeedbackTypeBug))
	mustCreateFeedback(t, repo, tctx("t2"), newFeedback("a1", models.FeedbackTypeBug))

	// The oldest item gets public activity, so it sorts first; it's done.
	base := time.Now().UTC().Add(time.Hour)
	if _, err := db.NewUpdate().Model((*models.Feedback)(nil)).
		Set("activity_at = ?", base).Set("status = ?", models.FeedbackStatusDone).
		Where("fb.id = ?", mine[0].ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	for i, internal := range []bool{false, true, false} {
		m := &models.FeedbackMessage{ID: "m" + string(rune('0'+i)), FeedbackID: mine[0].ID, Body: "b", Internal: internal}
		if _, err := db.NewInsert().Model(m).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	all, err := repo.ListMine(ctx, "a1", repository.FeedbackListFilter{State: repository.FeedbackStateAll})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].ID != mine[0].ID || all[0].ReplyCount != 2 || all[1].ReplyCount != 0 {
		t.Fatalf("all = %d rows, first %s with %d replies", len(all), all[0].ID, all[0].ReplyCount)
	}

	open, _ := repo.ListMine(ctx, "a1", repository.FeedbackListFilter{State: repository.FeedbackStateOpen})
	closed, _ := repo.ListMine(ctx, "a1", repository.FeedbackListFilter{State: repository.FeedbackStateClosed})
	if len(open) != 2 || len(closed) != 1 || closed[0].ID != mine[0].ID {
		t.Errorf("open %d closed %d", len(open), len(closed))
	}

	// Only the done item has activity past its creation, and it was never
	// opened, so it's the one unread; t2's and a2's items aren't counted.
	counts, err := repo.CountMine(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if counts != (repository.FeedbackCounts{All: 3, Open: 2, Unread: 1}) {
		t.Errorf("counts = %+v", counts)
	}

	page1, _ := repo.ListMine(ctx, "a1", repository.FeedbackListFilter{Limit: 2})
	last := page1[len(page1)-1]
	page2, _ := repo.ListMine(ctx, "a1", repository.FeedbackListFilter{Limit: 2, CursorActivity: last.ActivityAt, CursorID: last.ID})
	if len(page1) != 2 || len(page2) != 1 || page2[0].ID == page1[0].ID || page2[0].ID == page1[1].ID {
		t.Errorf("pages %d + %d overlap or miss", len(page1), len(page2))
	}
}

func TestFeedbackGetMineIsTheCallersOnly(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	f := newFeedback("a1", models.FeedbackTypeQuestion)
	mustCreateFeedback(t, repo, tctx("t1"), f)

	if _, err := repo.GetMine(tctx("t1"), f.ID, "a1"); err != nil {
		t.Fatalf("own item: %v", err)
	}
	if _, err := repo.GetMine(tctx("t1"), f.ID, "a2"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another account: %v", err)
	}
	if _, err := repo.GetMine(tctx("t2"), f.ID, "a1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another workspace: %v", err)
	}
	// Seen through what the read saw; a reply landing after it stays unread.
	read, _ := repo.GetMine(tctx("t1"), f.ID, "a1")
	if _, err := db.NewUpdate().Model((*models.Feedback)(nil)).Set("activity_at = now() + interval '1 minute'").
		Where("fb.id = ?", f.ID).Exec(tctx("t1")); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkSeen(tctx("t1"), f.ID, read.ActivityAt); err != nil {
		t.Fatal(err)
	}
	got, _ := repo.GetMine(tctx("t1"), f.ID, "a1")
	if got.TesterSeenAt == nil || !got.TesterSeenAt.Equal(read.ActivityAt) || !got.ActivityAt.After(*got.TesterSeenAt) {
		t.Errorf("seen = %v, read activity %v, activity now %v", got.TesterSeenAt, read.ActivityAt, got.ActivityAt)
	}
	// An older read never moves seen back.
	if err := repo.MarkSeen(tctx("t1"), f.ID, read.ActivityAt.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _ = repo.GetMine(tctx("t1"), f.ID, "a1")
	if !got.TesterSeenAt.Equal(read.ActivityAt) {
		t.Errorf("seen moved back to %v", got.TesterSeenAt)
	}
}

func TestFeedbackPublicTimelineHidesInternalNotesAndAdminEvents(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	f := newFeedback("a1", models.FeedbackTypeBug)
	mustCreateFeedback(t, repo, ctx, f)
	rows := []any{
		&models.FeedbackMessage{ID: "reply", FeedbackID: f.ID, Body: "on it", AuthorLabel: "Serhii · Ogen team"},
		&models.FeedbackMessage{ID: "note", FeedbackID: f.ID, Body: "internal", Internal: true},
		&models.FeedbackEvent{ID: "st", FeedbackID: f.ID, Kind: models.FeedbackEventStatus, FromStatus: "new", ToStatus: "in_review", Payload: models.JSONMap{}},
		&models.FeedbackEvent{ID: "tag", FeedbackID: f.ID, Kind: "tag", Payload: models.JSONMap{}},
	}
	for _, r := range rows {
		if _, err := db.NewInsert().Model(r).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tl, err := repo.PublicTimeline(ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Messages) != 1 || tl.Messages[0].ID != "reply" || len(tl.Events) != 1 || tl.Events[0].ID != "st" {
		t.Errorf("timeline = %+v", tl)
	}
}

func TestFeedbackOriginalReadsAnotherWorkspace(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	orig := newFeedback("a2", models.FeedbackTypeBug)
	mustCreateFeedback(t, repo, tctx("t2"), orig)
	ev := &models.FeedbackEvent{ID: "e1", FeedbackID: orig.ID, Kind: models.FeedbackEventStatus, FromStatus: "new", ToStatus: "in_development", Payload: models.JSONMap{}}
	if _, err := db.NewInsert().Model(ev).Exec(tctx("t2")); err != nil {
		t.Fatal(err)
	}
	got, tl, err := repo.Original(tctx("t1"), orig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Number != orig.Number || len(tl.Events) != 1 {
		t.Errorf("original %d, %d events", got.Number, len(tl.Events))
	}
}

func TestFeedbackTenantRefs(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	seedPost(t, db, "p1", "zernio", "", time.Now().UTC())

	_, post, err := repo.TenantRefs(tenantCtx(), "", "p1")
	if err != nil || !post {
		t.Errorf("own post: %v %v", post, err)
	}
	_, post, _ = repo.TenantRefs(tctx("t2"), "", "p1")
	if post {
		t.Error("another workspace's post reported")
	}
	campaign, post, _ := repo.TenantRefs(tenantCtx(), "missing", "")
	if campaign || post {
		t.Error("missing ids reported")
	}
}

func TestFeedbackSettingsAreSeeded(t *testing.T) {
	db := openNotifDB(t)
	s, err := repository.NewFeedbackRepository(db).Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !s.AssistantThumbs || s.AttachmentRetentionDays != 180 || !s.Prompts["first_post"] || s.Prompts["day_14"] {
		t.Errorf("settings = %+v", s)
	}
}

func TestFeedbackPromptStates(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")

	if err := repo.MarkPromptShown(ctx, "u1", "first_post"); err != nil {
		t.Fatal(err)
	}
	first, _ := repo.PromptStates(ctx, "u1")
	if len(first) != 1 || first[0].ShownAt == nil || first[0].DismissedAt != nil {
		t.Fatalf("after shown: %+v", first)
	}
	shownAt := *first[0].ShownAt
	if err := repo.MarkPromptShown(ctx, "u1", "first_post"); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkPromptDismissed(ctx, "u1", "first_post"); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkPromptDismissed(ctx, "u1", "day_14"); err != nil {
		t.Fatal(err)
	}
	f := newFeedback("a1", models.FeedbackTypeIdea)
	f.UserID, f.Source, f.PromptKey = new("u1"), models.FeedbackSourcePrompt, new("first_campaign")
	mustCreateFeedback(t, repo, ctx, f)

	states, err := repo.PromptStates(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]models.FeedbackPromptState{}
	for _, s := range states {
		byKey[s.Key] = s
	}
	if s := byKey["first_post"]; !s.ShownAt.Equal(shownAt) || s.DismissedAt == nil {
		t.Errorf("first_post = %+v, shown at %v", s, shownAt)
	}
	if s := byKey["day_14"]; s.ShownAt == nil || s.DismissedAt == nil {
		t.Errorf("day_14 dismissed unseen = %+v", s)
	}
	if s := byKey["first_campaign"]; s.AnsweredAt == nil || s.ShownAt == nil {
		t.Errorf("first_campaign answered = %+v", s)
	}
	if other, _ := repo.PromptStates(tctx("t2"), "u1"); len(other) != 0 {
		t.Errorf("another workspace sees %d states", len(other))
	}
}

func TestFeedbackPromptAnswerIsClaimedOnce(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	answer := func() error {
		f := newFeedback("a1", models.FeedbackTypeIdea)
		f.Source, f.PromptKey = models.FeedbackSourcePrompt, new("day_14")
		return repo.Create(ctx, f, nil)
	}
	if err := answer(); err != nil {
		t.Fatal(err)
	}
	if err := answer(); !errors.Is(err, repository.ErrPromptAnswered) {
		t.Fatalf("second answer: %v", err)
	}
	rows, _ := repo.ListMine(ctx, "a1", repository.FeedbackListFilter{})
	if len(rows) != 1 {
		t.Errorf("%d items, want the first answer only", len(rows))
	}
}

func TestFeedbackOneAssistantReportPerAnswer(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	report := func(account string) error {
		f := newFeedback(account, models.FeedbackTypeBug)
		f.Source, f.AssistantMessageID = models.FeedbackSourceAssistant, new("m1")
		return repo.Create(ctx, f, nil)
	}
	if err := report("a1"); err != nil {
		t.Fatal(err)
	}
	if err := report("a1"); !errors.Is(err, repository.ErrAssistantReportExists) {
		t.Fatalf("second report: %v", err)
	}
	if err := report("a2"); err != nil {
		t.Fatalf("another account's report: %v", err)
	}
	got, err := repo.AssistantReport(ctx, "m1", "a1")
	if err != nil || got.AccountID != "a1" {
		t.Fatalf("lookup: %v %v", got, err)
	}
	if _, err := repo.AssistantReport(ctx, "m2", "a1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("no report: %v", err)
	}
}

func TestFeedbackPromptFacts(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	joined := time.Now().UTC().Add(-15 * 24 * time.Hour).Truncate(time.Microsecond)
	u := &models.User{ID: "user-1", AccountID: "user-1", TenantID: models.DefaultTenantID, Name: "U", Email: "u@example.com", CreatedAt: joined, UpdatedAt: joined}
	if _, err := db.NewInsert().Model(u).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}

	facts, err := repo.PromptFacts(tenantCtx(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if facts.PublishedPost || facts.LiveCampaign || !facts.MemberSince.Equal(joined) {
		t.Errorf("before = %+v", facts)
	}
	// seedPost publishes a post created by user-1.
	seedPost(t, db, "p1", "zernio", "", time.Now().UTC())
	now := time.Now().UTC()
	c := &models.Campaign{
		ID: "c1", Name: "C", Description: "d", TargetPersona: "p", KeyMessages: "m", ToneGuidelines: "t",
		AssetIDs: models.StringSlice{}, TargetPlatforms: models.CampaignPlatforms{}, CampaignTypeID: "ctype-1",
		Language: "en", PublishingTime: "09:00", PublishingDays: models.StringSlice{}, SpreadMinutes: 15,
		GoalCadence: "month", Status: models.StatusActive, Currency: "USD", TagIDs: models.StringSlice{},
		CreatedBy: "user-1", CreatedAt: now, UpdatedAt: now,
	}
	if _, err := db.NewInsert().Model(c).Exec(tenantCtx()); err != nil {
		t.Fatal(err)
	}
	facts, err = repo.PromptFacts(tenantCtx(), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if !facts.PublishedPost || !facts.LiveCampaign {
		t.Errorf("after = %+v", facts)
	}
	if other, _ := repo.PromptFacts(tctx("t2"), "user-1"); other.PublishedPost || other.LiveCampaign {
		t.Errorf("another workspace = %+v", other)
	}
}

func TestFeedbackUpdateNewOnlyWhileNew(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	f := newFeedback("a1", models.FeedbackTypeBug)
	mustCreateFeedback(t, repo, ctx, f)
	ok, err := repo.UpdateNew(ctx, f.ID, "edited", models.JSONMap{"reasons": []string{"too_long"}})
	if err != nil || !ok {
		t.Fatalf("new item: %v %v", ok, err)
	}
	if _, err := db.NewUpdate().Model((*models.Feedback)(nil)).Set("status = 'in_review'").Where("fb.id = ?", f.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := repo.UpdateNew(ctx, f.ID, "again", models.JSONMap{}); ok {
		t.Error("updated an item in review")
	}
	got, _ := repo.GetMine(ctx, f.ID, "a1")
	if got.Message != "edited" {
		t.Errorf("message = %q", got.Message)
	}
}

func TestFeedbackFinalizeAttachmentConsumesTheUpload(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewFeedbackRepository(db)
	ctx := tctx("t1")
	pu := &models.PendingUpload{ID: "up1", CreatedBy: new("u1"), ContentType: "application/pdf",
		S3Key: "t/t1/feedback/up1/a.pdf", SizeBytes: 4, ExpiresAt: time.Now().Add(time.Hour)}
	if _, err := db.NewInsert().Model(pu).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.PendingUpload(ctx, "up1", "u2"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another user's upload: %v", err)
	}
	if _, err := repo.PendingUpload(tctx("t2"), "up1", "u1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another workspace's upload: %v", err)
	}
	got, err := repo.PendingUpload(ctx, "up1", "u1")
	if err != nil || got.ContentType != "application/pdf" {
		t.Fatalf("own upload: %v %v", got, err)
	}

	att := &models.FeedbackAttachment{ID: "up1", AccountID: "a1", Kind: models.FeedbackAttachmentFile,
		Name: "a.pdf", MimeType: "application/pdf", SizeBytes: 4, S3Key: pu.S3Key}
	if err := repo.FinalizeAttachment(ctx, "up1", att); err != nil {
		t.Fatal(err)
	}
	if att.CreatedAt.IsZero() {
		t.Error("created_at not returned")
	}
	if _, err := repo.PendingUpload(ctx, "up1", "u1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("pending upload kept: %v", err)
	}
	again := *att
	if err := repo.FinalizeAttachment(ctx, "up1", &again); !errors.Is(err, repository.ErrPendingUploadGone) {
		t.Errorf("second finalize: %v", err)
	}
	if _, err := repo.Attachment(ctx, "up1", "a1"); err != nil {
		t.Errorf("attachment: %v", err)
	}
	if _, err := repo.Attachment(ctx, "up1", "a2"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another account's attachment: %v", err)
	}
}
