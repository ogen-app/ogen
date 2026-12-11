package server

import (
	"context"
	"database/sql"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	feedbackv1 "github.com/ogen-app/ogen/gen/feedback/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/pgtest"
	"github.com/ogen-app/ogen/src/usecase/feedback"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// signingStorage signs any key as https://signed/<key>.
type signingStorage struct{ storage.Storage }

func (signingStorage) PresignedGetURL(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://signed/" + key, nil
}

type feedbackFixture struct {
	cli      feedbackv1.FeedbackAdminServiceClient
	ids      map[string]string // name -> feedback id
	db       *bun.DB
	notified *recordingNotifier
	emailed  *recordingEmailer
}

type recordingNotifier struct {
	mu   sync.Mutex
	sent []string // user: title
	err  error
}

func (n *recordingNotifier) EmitTx(_ context.Context, _ bun.IDB, userID string, spec notify.Spec) (*models.Notification, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.err != nil {
		return nil, n.err
	}
	n.sent = append(n.sent, userID+": "+spec.Title)
	return nil, nil
}

func (*recordingNotifier) Publish(context.Context, *models.Notification) {}

func (n *recordingNotifier) titles() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Sorted(slices.Values(n.sent))
}

type recordingEmailer struct {
	mu   sync.Mutex
	sent []string // user: template
}

func (e *recordingEmailer) EnqueueFeedbackEmailTx(_ context.Context, _ *sql.Tx, userID, _, templateKey, _ string, _ models.FeedbackEmailView) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, userID+": "+templateKey)
	return nil
}

// newFeedbackFixture serves FeedbackAdminService over a live listener on a
// migrated Postgres seeded with two workspaces:
//   - acme: tier fx-pro, group fx-beta, testers ann (owner) and bob (removed since);
//   - zeta: tier fx-free, tester cat.
func newFeedbackFixture(t *testing.T) *feedbackFixture {
	t.Helper()
	const token = "feedback-admin-token"
	db := pgtest.MustDB()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec("SET session_replication_role = replica"); err != nil {
		t.Fatalf("disable fks: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := t.Context()
	now := time.Now().UTC()
	exec := func(m any) {
		t.Helper()
		if _, err := db.NewInsert().Model(m).Exec(tenantctx.WithSystem(ctx)); err != nil {
			t.Fatalf("seed %T: %v", m, err)
		}
	}
	exec(&models.TenantTier{ID: "fx-pro", Name: "Fixture Pro", CreatedAt: now, UpdatedAt: now})
	exec(&models.TenantTier{ID: "fx-free", Name: "Fixture Free", CreatedAt: now, UpdatedAt: now})
	exec(&models.TenantGroup{ID: "fx-beta", Name: "Fixture beta", CreatedAt: now, UpdatedAt: now})
	exec(&models.Tenant{ID: "acme", Name: "Acme", Slug: "acme", TierID: "fx-pro", Status: models.TenantStatusActive, CreatedAt: now, UpdatedAt: now})
	exec(&models.Tenant{ID: "zeta", Name: "Zeta Co", Slug: "zeta", TierID: "fx-free", Status: models.TenantStatusActive, CreatedAt: now, UpdatedAt: now})
	exec(&models.TenantGroupAssignment{TenantID: "acme", GroupID: "fx-beta", CreatedAt: now})
	exec(&models.User{ID: "u-ann", AccountID: "a-ann", TenantID: "acme", Name: "Ann Lee", Email: "ann@acme.io", Role: models.RoleOwner, CreatedAt: now, UpdatedAt: now})
	exec(&models.User{ID: "u-cat", AccountID: "a-cat", TenantID: "zeta", Name: "Cat", Email: "cat@zeta.io", Role: models.RoleMember, CreatedAt: now, UpdatedAt: now})

	repo := repository.NewFeedbackRepository(db)
	ids := map[string]string{}
	create := func(name, tenant, account, user, author string, typ models.FeedbackType, msg string, rating *int, at time.Time) {
		t.Helper()
		f := &models.Feedback{
			AccountID: account, AuthorName: author, AuthorEmail: author + "@mail.io",
			Type: typ, Source: models.FeedbackSourceForm, Message: msg, Rating: rating, Status: models.FeedbackStatusNew,
		}
		if user != "" {
			f.UserID = new(user)
		}
		if err := repo.Create(tenantctx.With(ctx, tenant), f, nil); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := db.NewUpdate().Model((*models.Feedback)(nil)).Set("created_at = ?, updated_at = ?", at, at).
			Where("fb.id = ?", f.ID).Exec(tenantctx.WithSystem(ctx)); err != nil {
			t.Fatal(err)
		}
		ids[name] = f.ID
	}
	day := 24 * time.Hour
	create("crash", "acme", "a-ann", "u-ann", "Ann", models.FeedbackTypeBug, "The calendar crashes on drag\nsteps…", nil, now.Add(-5*day))
	create("idea", "acme", "a-ann", "u-ann", "Ann", models.FeedbackTypeIdea, "Dark mode please", nil, now.Add(-4*day))
	create("bob", "acme", "a-bob", "", "Bob", models.FeedbackTypeBug, "Export to CSV fails", nil, now.Add(-3*day))
	create("praise", "zeta", "a-cat", "u-cat", "Cat", models.FeedbackTypePraise, "Love the planner", new(5), now.Add(-2*day))
	create("dup", "zeta", "a-cat", "u-cat", "Cat", models.FeedbackTypeBug, "Calendar crash when dragging", nil, now.Add(-1*day))

	sys := tenantctx.WithSystem(ctx)
	set := func(id, expr string, args ...any) {
		t.Helper()
		if _, err := db.NewUpdate().Model((*models.Feedback)(nil)).Set(expr, args...).Where("fb.id = ?", id).Exec(sys); err != nil {
			t.Fatal(err)
		}
	}
	set(ids["dup"], "status = 'duplicate', merged_into_id = ?", ids["crash"])
	set(ids["crash"], "assignee_email = 'serhii@ogen.app'")
	set(ids["idea"], "status = 'backlog'")
	exec(&models.FeedbackTag{TenantScoped: models.TenantScoped{TenantID: "acme"}, FeedbackID: ids["crash"], Tag: "calendar"})
	exec(&models.FeedbackIssueLink{TenantScoped: models.TenantScoped{TenantID: "acme"}, FeedbackID: ids["crash"],
		Provider: "linear", IssueID: "lin-1", Key: "CON-700", URL: "https://linear.app/x", Title: "Calendar crash", StateType: "started", StateName: "In Progress", SyncedAt: now})
	exec(&models.FeedbackAttachment{TenantScoped: models.TenantScoped{TenantID: "acme"}, ID: "att-1", FeedbackID: new(ids["crash"]), AccountID: "a-ann",
		Kind: models.FeedbackAttachmentImage, Name: "shot.png", MimeType: "image/png", SizeBytes: 10, S3Key: "t/acme/feedback/att-1/saved/x/shot.png", CreatedAt: now})
	exec(&models.FeedbackAttachment{TenantScoped: models.TenantScoped{TenantID: "acme"}, ID: "att-old", FeedbackID: new(ids["crash"]), AccountID: "a-ann",
		Kind: models.FeedbackAttachmentFile, Name: "old.pdf", MimeType: "application/pdf", SizeBytes: 10, S3Key: "k-old", CreatedAt: now.Add(-time.Hour), PurgedAt: new(now)})
	exec(&models.FeedbackMessage{TenantScoped: models.TenantScoped{TenantID: "acme"}, ID: "m-reply", FeedbackID: ids["crash"], Body: "Looking", Author: "serhii@ogen.app",
		AuthorName: "Serhii", AuthorLabel: "Serhii · Ogen team", CreatedAt: now.Add(-2 * time.Hour)})
	exec(&models.FeedbackMessage{TenantScoped: models.TenantScoped{TenantID: "acme"}, ID: "m-note", FeedbackID: ids["crash"], Body: "Repro on Safari", Internal: true,
		Author: "serhii@ogen.app", AuthorName: "Serhii", CreatedAt: now.Add(-time.Hour)})
	exec(&models.FeedbackEvent{TenantScoped: models.TenantScoped{TenantID: "acme"}, ID: "e-1", FeedbackID: ids["crash"], Kind: models.FeedbackEventStatus,
		FromStatus: "new", ToStatus: "in_review", Actor: "serhii@ogen.app", ActorKind: "admin", ActorName: "Serhii", Payload: models.JSONMap{}, CreatedAt: now.Add(-3 * time.Hour)})

	adminRepo := repository.NewFeedbackAdminRepository(db)
	notified, emailed := &recordingNotifier{}, &recordingEmailer{}
	srv, err := New(Deps{
		Token: token,
		Feedback: FeedbackAdmin{
			Repo: adminRepo, Storage: signingStorage{},
			Admin: feedback.NewAdmin(adminRepo, repo, notified, emailed, nil, "https://app.example"),
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoker(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), method, req, reply, cc, opts...)
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &feedbackFixture{cli: feedbackv1.NewFeedbackAdminServiceClient(conn), ids: ids, db: db, notified: notified, emailed: emailed}
}

func (fx *feedbackFixture) names(items []*feedbackv1.FeedbackSummary) []string {
	byID := map[string]string{}
	for name, id := range fx.ids {
		byID[id] = name
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, byID[it.GetId()])
	}
	return out
}

func TestFeedbackAdminListFilters(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	list := func(f *feedbackv1.FeedbackFilter, sort string) []string {
		t.Helper()
		resp, err := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{Filter: f, Sort: sort})
		if err != nil {
			t.Fatalf("list %v: %v", f, err)
		}
		return fx.names(resp.GetItems())
	}
	cases := []struct {
		name   string
		filter *feedbackv1.FeedbackFilter
		sort   string
		want   []string
	}{
		{"inbox, oldest first", nil, "", []string{"crash", "idea", "bob", "praise", "dup"}},
		{"newest first", nil, "received_desc", []string{"dup", "praise", "bob", "idea", "crash"}},
		{"status", &feedbackv1.FeedbackFilter{Statuses: []string{"new"}}, "", []string{"crash", "bob", "praise"}},
		{"type", &feedbackv1.FeedbackFilter{Types: []string{"idea", "praise"}}, "", []string{"idea", "praise"}},
		{"workspace", &feedbackv1.FeedbackFilter{TenantId: "zeta"}, "", []string{"praise", "dup"}},
		{"tier", &feedbackv1.FeedbackFilter{TierIds: []string{"fx-pro"}}, "", []string{"crash", "idea", "bob"}},
		{"group", &feedbackv1.FeedbackFilter{GroupIds: []string{"fx-beta"}}, "", []string{"crash", "idea", "bob"}},
		{"assignee", &feedbackv1.FeedbackFilter{Assignee: "Serhii@ogen.app"}, "", []string{"crash"}},
		{"unassigned", &feedbackv1.FeedbackFilter{Assignee: "none"}, "", []string{"idea", "bob", "praise", "dup"}},
		{"has issue", &feedbackv1.FeedbackFilter{HasIssue: new(true)}, "", []string{"crash"}},
		{"no issue", &feedbackv1.FeedbackFilter{HasIssue: new(false), Statuses: []string{"new"}}, "", []string{"bob", "praise"}},
		{"issue key", &feedbackv1.FeedbackFilter{IssueKey: "CON-700"}, "", []string{"crash"}},
		{"issue state", &feedbackv1.FeedbackFilter{IssueStateTypes: []string{"completed"}}, "", []string{}},
		{"attachments", &feedbackv1.FeedbackFilter{HasAttachments: new(true)}, "", []string{"crash"}},
		{"rating", &feedbackv1.FeedbackFilter{RatingMin: 4}, "", []string{"praise"}},
		{"text", &feedbackv1.FeedbackFilter{Query: "calendar"}, "", []string{"crash", "dup"}},
		{"text is literal", &feedbackv1.FeedbackFilter{Query: "100%"}, "", []string{}},
		{"workspace name", &feedbackv1.FeedbackFilter{Query: "zeta"}, "", []string{"praise", "dup"}},
		{"tag", &feedbackv1.FeedbackFilter{Tags: []string{"calendar"}}, "", []string{"crash"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := list(tc.filter, tc.sort); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}

	// FB-<n> finds the item by number.
	got, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Id{Id: fx.ids["bob"]}})
	if err != nil {
		t.Fatal(err)
	}
	if names := list(&feedbackv1.FeedbackFilter{Query: got.GetFeedback().GetSummary().GetDisplayId()}, ""); !slices.Equal(names, []string{"bob"}) {
		t.Errorf("by display id: %v", names)
	}

	for _, bad := range []*feedbackv1.ListFeedbackRequest{
		{Filter: &feedbackv1.FeedbackFilter{Statuses: []string{"open"}}},
		{Sort: "oldest"},
		{PageSize: 101},
		{PageToken: "%%%"},
	} {
		if _, err := fx.cli.ListFeedback(ctx, bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%v: got %v, want InvalidArgument", bad, err)
		}
	}
}

// A number in the query also matches a workspace named with it.
func TestFeedbackAdminNumericWorkspaceSearch(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := fx.db.NewInsert().Model(&models.Tenant{ID: "y2024", Name: "Studio 2024", Slug: "y2024", TierID: "fx-free",
		Status: models.TenantStatusActive, CreatedAt: now, UpdatedAt: now}).Exec(tenantctx.WithSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	f := &models.Feedback{AccountID: "a-dan", AuthorName: "Dan", Type: models.FeedbackTypeQuestion, Source: models.FeedbackSourceForm,
		Message: "How do I invite my team?", Status: models.FeedbackStatusNew}
	if err := repository.NewFeedbackRepository(fx.db).Create(tenantctx.With(ctx, "y2024"), f, nil); err != nil {
		t.Fatal(err)
	}
	resp, err := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{Filter: &feedbackv1.FeedbackFilter{Query: "2024"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetItems()) != 1 || resp.GetItems()[0].GetId() != f.ID {
		t.Errorf("items = %v", resp.GetItems())
	}
}

func TestFeedbackAdminPagesAndCounts(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	var seen []string
	token := ""
	for range 3 {
		resp, err := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{PageSize: 2, PageToken: token})
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, fx.names(resp.GetItems())...)
		token = resp.GetNextPageToken()
		if token == "" {
			break
		}
	}
	if want := []string{"crash", "idea", "bob", "praise", "dup"}; !slices.Equal(seen, want) || token != "" {
		t.Errorf("pages = %v (token %q), want %v", seen, token, want)
	}
	// A token of one sort is refused under another.
	first, _ := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{PageSize: 1})
	if _, err := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{PageSize: 1, Sort: "received_desc", PageToken: first.GetNextPageToken()}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("token across sorts: %v", err)
	}

	counts, err := fx.cli.CountByStatus(ctx, &feedbackv1.CountByStatusRequest{Filter: &feedbackv1.FeedbackFilter{
		TierIds: []string{"fx-pro"}, Statuses: []string{"backlog"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if counts.GetTotal() != 3 || counts.GetCounts()["new"] != 2 || counts.GetCounts()["backlog"] != 1 {
		t.Errorf("counts = %v total %d", counts.GetCounts(), counts.GetTotal())
	}
}

func TestFeedbackAdminGet(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	resp, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Id{Id: fx.ids["crash"]}})
	if err != nil {
		t.Fatal(err)
	}
	f := resp.GetFeedback()
	s := f.GetSummary()
	if s.GetTitle() != "The calendar crashes on drag" || s.GetAssigneeEmail() != "serhii@ogen.app" || !s.GetHasAttachments() {
		t.Errorf("summary = %v", s)
	}
	if w := s.GetWorkspace(); w.GetName() != "Acme" || w.GetTierName() != "Fixture Pro" || len(w.GetGroups()) != 1 || w.GetGroups()[0].GetName() != "Fixture beta" {
		t.Errorf("workspace = %v", w)
	}
	if tr := s.GetTester(); tr.GetUserId() != "u-ann" || tr.GetName() != "Ann Lee" || tr.GetRole() != "owner" || tr.GetRemoved() {
		t.Errorf("tester = %v", tr)
	}
	if !slices.Equal(s.GetTags(), []string{"calendar"}) || len(s.GetIssueLinks()) != 1 || s.GetIssueLinks()[0].GetStateType() != "started" {
		t.Errorf("tags %v links %v", s.GetTags(), s.GetIssueLinks())
	}
	atts := f.GetAttachments()
	if len(atts) != 2 || atts[0].GetUrl() != "" || !atts[0].GetPurged() || atts[1].GetUrl() != "https://signed/t/acme/feedback/att-1/saved/x/shot.png" {
		t.Errorf("attachments = %v", atts)
	}
	var kinds []string
	for _, e := range resp.GetTimeline() {
		switch {
		case e.GetMessage() != nil && e.GetMessage().GetInternal():
			kinds = append(kinds, "note")
		case e.GetMessage() != nil:
			kinds = append(kinds, "reply")
		default:
			kinds = append(kinds, e.GetEvent().GetKind()+":"+e.GetEvent().GetActor().GetKind())
		}
	}
	if want := []string{"status:admin", "reply", "note"}; !slices.Equal(kinds, want) {
		t.Errorf("timeline = %v, want %v", kinds, want)
	}
	if fx.names(resp.GetDuplicates())[0] != "dup" || len(resp.GetDuplicates()) != 1 {
		t.Errorf("duplicates = %v", fx.names(resp.GetDuplicates()))
	}
	if r := resp.GetReporter(); r.GetFeedbackCount() != 2 || r.GetOpenCount() != 2 {
		t.Errorf("reporter = %v", r)
	}

	// A duplicate points at its original; a removed tester keeps their name.
	dup, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Id{Id: fx.ids["dup"]}})
	if err != nil || dup.GetDuplicateOf().GetId() != fx.ids["crash"] {
		t.Errorf("duplicate_of = %v, %v", dup.GetDuplicateOf(), err)
	}
	bob, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Number{Number: dup.GetFeedback().GetSummary().GetNumber() - 2}})
	if err != nil {
		t.Fatal(err)
	}
	if tr := bob.GetFeedback().GetSummary().GetTester(); !tr.GetRemoved() || tr.GetName() != "Bob" || tr.GetUserId() != "" {
		t.Errorf("removed tester = %v", tr)
	}

	if _, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Id{Id: "missing"}}); status.Code(err) != codes.NotFound {
		t.Errorf("missing: %v", err)
	}
	if _, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no key: %v", err)
	}
}

func TestFeedbackAdminAttachmentURL(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	resp, err := fx.cli.GetAttachmentURL(ctx, &feedbackv1.GetAttachmentURLRequest{AttachmentId: "att-1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetUrl() != "https://signed/t/acme/feedback/att-1/saved/x/shot.png" || !resp.GetExpiresAt().AsTime().After(time.Now()) {
		t.Errorf("url = %v", resp)
	}
	if _, err := fx.cli.GetAttachmentURL(ctx, &feedbackv1.GetAttachmentURLRequest{AttachmentId: "att-old"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("purged: %v", err)
	}
	if _, err := fx.cli.GetAttachmentURL(ctx, &feedbackv1.GetAttachmentURLRequest{AttachmentId: "nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("missing: %v", err)
	}
}
