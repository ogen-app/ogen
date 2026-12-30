package server

import (
	"context"
	"database/sql"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	emailv1 "github.com/ogen-app/ogen/gen/email/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/outbox"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/pgtest"
	"github.com/ogen-app/ogen/src/usecase/journeys"
	"github.com/ogen-app/ogen/src/usecase/marketing"
)

type countedConfirms struct{ n int }

func (c *countedConfirms) EnqueueContactConfirmTx(context.Context, *sql.Tx, string, string, string) error {
	c.n++
	return nil
}

// marketingClient serves MarketingAdminService over a live listener on a
// migrated Postgres. The accounts trigger runs, so seeded accounts become
// contacts.
func marketingClient(t *testing.T) (emailv1.MarketingAdminServiceClient, *sql.DB, *countedConfirms) {
	t.Helper()
	const token = "marketing-admin-token"
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })

	topics := repository.NewEmailTopicRepository(db)
	contacts := repository.NewEmailContactRepository(db)
	audiences := repository.NewEmailAudienceRepository(db)
	supp := repository.NewEmailSuppressionRepository(db)
	confirms := &countedConfirms{}
	if _, err := templates.SeedDefaults(t.Context(), repository.NewEmailTemplateRepository(db)); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Deps{
		Token:            token,
		Tiers:            repository.NewTenantTierRepository(db),
		Groups:           repository.NewTenantGroupRepository(db),
		Tenants:          repository.NewTenantRepository(db),
		TierVersions:     repository.NewTenantTierVersionRepository(db),
		TierAssignments:  repository.NewTenantTierAssignmentRepository(db),
		Platforms:        repository.NewPlatformRepository(db),
		PlatformLimits:   repository.NewPlatformGlobalLimitsRepository(db),
		FlowModelConfigs: repository.NewFlowModelConfigRepository(db),
		Marketing: &MarketingAdmin{
			Topics: topics, Contacts: contacts, Audiences: audiences, Suppressions: supp,
			Logs: repository.NewEmailLogRepository(db), Groups: repository.NewTenantGroupRepository(db),
			Weekly:   repository.NewWeeklyReportRepository(db),
			Prefs:    marketing.New(db, topics, contacts, supp),
			Importer: marketing.NewImporter(db, topics, contacts, supp, audiences, confirms),
			Journeys: journeys.New(journeys.Deps{
				Journeys: repository.NewEmailJourneyRepository(db), Facts: repository.NewJourneyFacts(db),
				Logs: repository.NewEmailLogRepository(db), Tenants: repository.NewTenantRepository(db),
				Contacts: contacts, Topics: topics, Suppressions: supp, Templates: repository.NewEmailTemplateRepository(db),
				Steps: queues.NewEnqueuer(outbox.NewWriter(db.DB)),
			}),
			JourneyRepo: repository.NewEmailJourneyRepository(db),
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoker(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), method, req, reply, cc, opts...)
		}))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	for _, q := range []string{
		`INSERT INTO tenant_groups (id, name) VALUES ('beta', 'Beta')`,
		`INSERT INTO tenants (id, name, slug, tier_id) VALUES ('t1', 'Acme', 't1', 'default'), ('t2', 'Other', 't2', 'default')`,
		`INSERT INTO tenant_group_assignments (tenant_id, group_id) VALUES ('t1', 'beta')`,
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('a-ann', 'Ann@X.test', 'x', 'Ann'), ('a-bob', 'bob@x.test', 'x', 'Bob')`,
		`INSERT INTO users (id, name, email, tenant_id, account_id, role) VALUES
			('u-ann', 'Ann', 'Ann@X.test', 't1', 'a-ann', 'owner'), ('u-bob', 'Bob', 'bob@x.test', 't2', 'a-bob', 'member')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return emailv1.NewMarketingAdminServiceClient(conn), db.DB, confirms
}

func wantCode(t *testing.T, what string, err error, want codes.Code) {
	t.Helper()
	if status.Code(err) != want {
		t.Fatalf("%s: got %v (%v), want %v", what, status.Code(err), err, want)
	}
}

func contactByEmail(t *testing.T, cli emailv1.MarketingAdminServiceClient, email string) *emailv1.Contact {
	t.Helper()
	res, err := cli.ListContacts(t.Context(), &emailv1.ListContactsRequest{Query: email})
	if err != nil || len(res.Contacts) != 1 {
		t.Fatalf("find %s: %+v, %v", email, res, err)
	}
	return res.Contacts[0]
}

func TestMarketingAdminContacts(t *testing.T) {
	cli, _, _ := marketingClient(t)
	ctx := t.Context()

	owners, err := cli.ListContacts(ctx, &emailv1.ListContactsRequest{Conditions: []*emailv1.Condition{{Field: "role", Op: "is", Values: []string{"owner"}}}})
	if err != nil || len(owners.Contacts) != 1 {
		t.Fatalf("owners = %+v, %v", owners, err)
	}
	ann := owners.Contacts[0]
	if ann.Email != "ann@x.test" || ann.Status != "subscribed" || len(ann.Topics) != 3 || len(ann.Workspaces) != 1 || !ann.Workspaces[0].WeeklyReport || ann.Workspaces[0].TierName != "Default" {
		t.Fatalf("ann = %+v", ann)
	}
	_, err = cli.ListContacts(ctx, &emailv1.ListContactsRequest{Conditions: []*emailv1.Condition{{Field: "mood", Op: "is", Values: []string{"x"}}}})
	wantCode(t, "unknown field", err, codes.InvalidArgument)

	page, err := cli.ListContacts(ctx, &emailv1.ListContactsRequest{PageSize: 1})
	if err != nil || len(page.Contacts) != 1 || page.NextPageToken == "" {
		t.Fatalf("page 1 = %+v, %v", page, err)
	}
	rest, err := cli.ListContacts(ctx, &emailv1.ListContactsRequest{PageSize: 1, PageToken: page.NextPageToken})
	if err != nil || len(rest.Contacts) != 1 || rest.Contacts[0].Id == page.Contacts[0].Id || rest.NextPageToken != "" {
		t.Fatalf("page 2 = %+v, %v", rest, err)
	}

	// An operator turns Tips off.
	got, err := cli.UpdateContactTopics(ctx, &emailv1.UpdateContactTopicsRequest{Id: ann.Id, Topics: map[string]bool{models.TopicTipsOnboarding: false}, ActorEmail: "op@ogen.test"})
	if err != nil || got.Contact.Status != "some_topics_off" || got.Contact.Topics[1].Source != "operator" || got.Contact.Topics[1].ChangedBy != "op@ogen.test" {
		t.Fatalf("update topics = %+v, %v", got, err)
	}
	_, err = cli.UpdateContactTopics(ctx, &emailv1.UpdateContactTopicsRequest{Id: ann.Id, Topics: map[string]bool{"nope": true}})
	wantCode(t, "unknown topic", err, codes.InvalidArgument)
	_, err = cli.GetContact(ctx, &emailv1.GetContactRequest{Id: "nope"})
	wantCode(t, "unknown contact", err, codes.NotFound)

	count, err := cli.CountContacts(ctx, &emailv1.CountContactsRequest{})
	if err != nil || count.Total != 2 || len(count.Topics) != 3 || count.Topics[0].Reach != 2 || count.Topics[1].Reach != 1 {
		t.Fatalf("count = %+v, %v", count, err)
	}

	// The weekly report of an owned workspace only.
	wr, err := cli.SetContactWeeklyReport(ctx, &emailv1.SetContactWeeklyReportRequest{Id: ann.Id, TenantId: "t1", On: false})
	if err != nil || wr.Contact.Workspaces[0].WeeklyReport {
		t.Fatalf("weekly off = %+v, %v", wr, err)
	}
	_, err = cli.SetContactWeeklyReport(ctx, &emailv1.SetContactWeeklyReportRequest{Id: ann.Id, TenantId: "t2", On: false})
	wantCode(t, "not owned", err, codes.FailedPrecondition)

	// Unsubscribe from all, see the suppression, lift it.
	un, err := cli.UnsubscribeContactFromAll(ctx, &emailv1.UnsubscribeContactFromAllRequest{Id: ann.Id})
	if err != nil || un.Contact.Status != "unsubscribed" {
		t.Fatalf("unsubscribe = %+v, %v", un, err)
	}
	detail, err := cli.GetContact(ctx, &emailv1.GetContactRequest{Id: ann.Id})
	if err != nil || len(detail.Suppressions) != 1 || detail.Suppressions[0].Scope != "marketing" {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	supps, err := cli.ListSuppressions(ctx, &emailv1.ListSuppressionsRequest{Query: "ANN", Scope: "marketing"})
	if err != nil || len(supps.Suppressions) != 1 {
		t.Fatalf("suppressions = %+v, %v", supps, err)
	}
	_, err = cli.ListSuppressions(ctx, &emailv1.ListSuppressionsRequest{Scope: "some"})
	wantCode(t, "bad scope", err, codes.InvalidArgument)
	if _, err := cli.DeleteSuppression(ctx, &emailv1.DeleteSuppressionRequest{Id: supps.Suppressions[0].Id}); err != nil {
		t.Fatal(err)
	}
	if c := contactByEmail(t, cli, "ann@x.test"); c.Status != "some_topics_off" {
		t.Fatalf("after resubscribe: %s", c.Status)
	}
	_, err = cli.DeleteSuppression(ctx, &emailv1.DeleteSuppressionRequest{Id: supps.Suppressions[0].Id})
	wantCode(t, "delete twice", err, codes.NotFound)
}

func TestMarketingAdminTopics(t *testing.T) {
	cli, _, _ := marketingClient(t)
	ctx := t.Context()

	list, err := cli.ListTopics(ctx, &emailv1.ListTopicsRequest{})
	if err != nil || len(list.Topics) != 3 || list.Topics[0].Reach != 2 || list.Topics[2].Reach != 0 {
		t.Fatalf("topics = %+v, %v", list, err)
	}
	_, err = cli.CreateTopic(ctx, &emailv1.CreateTopicRequest{Key: "Bad Key", Name: "x"})
	wantCode(t, "bad key", err, codes.InvalidArgument)
	made, err := cli.CreateTopic(ctx, &emailv1.CreateTopicRequest{Key: "webinars", Name: "Webinars", SubscribeNew: false})
	if err != nil || made.Topic.Position != 4 {
		t.Fatalf("create = %+v, %v", made, err)
	}
	_, err = cli.CreateTopic(ctx, &emailv1.CreateTopicRequest{Key: "webinars", Name: "Again"})
	wantCode(t, "duplicate", err, codes.AlreadyExists)
	up, err := cli.UpdateTopic(ctx, &emailv1.UpdateTopicRequest{Key: "webinars", Name: "Live sessions", Position: 0})
	if err != nil || up.Topic.Name != "Live sessions" || up.Topic.SubscribeNew {
		t.Fatalf("update = %+v, %v", up, err)
	}
	arch, err := cli.ArchiveTopic(ctx, &emailv1.ArchiveTopicRequest{Key: "webinars"})
	if err != nil || arch.Topic.ArchivedAt == nil {
		t.Fatalf("archive = %+v, %v", arch, err)
	}
	_, err = cli.ArchiveTopic(ctx, &emailv1.ArchiveTopicRequest{Key: "nope"})
	wantCode(t, "archive unknown", err, codes.NotFound)

	// A saved topic carries the reach the list shows: a new topic that
	// subscribes new contacts already reaches those who haven't chosen it.
	first := list.Topics[0]
	saved, err := cli.UpdateTopic(ctx, &emailv1.UpdateTopicRequest{Key: first.Key, Name: first.Name, Description: first.Description, Position: first.Position})
	if err != nil || saved.Topic.Reach != first.Reach {
		t.Fatalf("update reach = %+v, %v; want %d", saved, err, first.Reach)
	}
	launches, err := cli.CreateTopic(ctx, &emailv1.CreateTopicRequest{Key: "launches", Name: "Launches", SubscribeNew: true})
	if err != nil || launches.Topic.Reach == 0 {
		t.Fatalf("create reach = %+v, %v", launches, err)
	}
	relisted, err := cli.ListTopics(ctx, &emailv1.ListTopicsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tp := range relisted.Topics {
		if tp.Key == "launches" && tp.Reach != launches.Topic.Reach {
			t.Fatalf("listed reach %d, created reach %d", tp.Reach, launches.Topic.Reach)
		}
	}
}

func TestMarketingAdminAudiences(t *testing.T) {
	cli, _, _ := marketingClient(t)
	ctx := t.Context()
	ann := contactByEmail(t, cli, "ann@x.test")
	bob := contactByEmail(t, cli, "bob@x.test")

	list, err := cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "VIPs", Kind: "list", ActorEmail: "op@ogen.test"})
	if err != nil || list.Audience.MemberCount != 0 || list.Audience.CreatedBy != "op@ogen.test" {
		t.Fatalf("create list = %+v, %v", list, err)
	}
	added, err := cli.AddContactsToList(ctx, &emailv1.AddContactsToListRequest{AudienceId: list.Audience.Id, ContactIds: []string{ann.Id, bob.Id}})
	if err != nil || added.Added != 2 {
		t.Fatalf("add = %+v, %v", added, err)
	}
	removed, err := cli.RemoveContactsFromList(ctx, &emailv1.RemoveContactsFromListRequest{AudienceId: list.Audience.Id, ContactIds: []string{bob.Id}})
	if err != nil || removed.Removed != 1 {
		t.Fatalf("remove = %+v, %v", removed, err)
	}

	synced, err := cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "Beta", Kind: "list", GroupId: "beta"})
	if err != nil || synced.Audience.MemberCount != 1 {
		t.Fatalf("synced = %+v, %v", synced, err)
	}
	_, err = cli.AddContactsToList(ctx, &emailv1.AddContactsToListRequest{AudienceId: synced.Audience.Id, ContactIds: []string{bob.Id}})
	wantCode(t, "add to synced", err, codes.FailedPrecondition)
	_, err = cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "Gone", Kind: "list", GroupId: "nope"})
	wantCode(t, "unknown group", err, codes.NotFound)

	members := &emailv1.Rules{Conditions: []*emailv1.Condition{{Field: "role", Op: "is", Values: []string{"member"}}}}
	seg, err := cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "Members", Kind: "segment", Rules: members})
	if err != nil || seg.Audience.MemberCount != 1 || seg.Audience.Rules.Match != "all" {
		t.Fatalf("segment = %+v, %v", seg, err)
	}
	_, err = cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "No rules", Kind: "segment"})
	wantCode(t, "segment without rules", err, codes.InvalidArgument)
	_, err = cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "Status", Kind: "segment", Rules: &emailv1.Rules{Conditions: []*emailv1.Condition{{Field: "status", Op: "is", Values: []string{"subscribed"}}}}})
	wantCode(t, "filter-only field in a segment", err, codes.InvalidArgument)
	_, err = cli.AddContactsToList(ctx, &emailv1.AddContactsToListRequest{AudienceId: seg.Audience.Id, ContactIds: []string{ann.Id}})
	wantCode(t, "add to segment", err, codes.FailedPrecondition)

	everyone := &emailv1.Rules{Match: "any", Conditions: append(members.Conditions, &emailv1.Condition{Field: "group", Op: "is", Values: []string{"beta"}})}
	up, err := cli.UpdateAudience(ctx, &emailv1.UpdateAudienceRequest{Id: seg.Audience.Id, Name: "Everyone", Rules: everyone})
	if err != nil || up.Audience.MemberCount != 2 || up.Audience.Kind != "segment" {
		t.Fatalf("update = %+v, %v", up, err)
	}

	preview, err := cli.PreviewAudience(ctx, &emailv1.PreviewAudienceRequest{Target: &emailv1.PreviewAudienceRequest_Rules{Rules: everyone}})
	if err != nil || preview.Count != 2 || preview.WorkspaceCount != 2 || len(preview.Sample) != 2 || len(preview.Topics) != 3 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	byID, err := cli.PreviewAudience(ctx, &emailv1.PreviewAudienceRequest{Target: &emailv1.PreviewAudienceRequest_AudienceId{AudienceId: list.Audience.Id}})
	if err != nil || byID.Count != 1 || byID.Sample[0].Id != ann.Id {
		t.Fatalf("preview list = %+v, %v", byID, err)
	}
	inList, err := cli.ListContacts(ctx, &emailv1.ListContactsRequest{AudienceId: synced.Audience.Id})
	if err != nil || len(inList.Contacts) != 1 || inList.Contacts[0].Id != ann.Id {
		t.Fatalf("synced members = %+v, %v", inList, err)
	}
	detail, err := cli.GetContact(ctx, &emailv1.GetContactRequest{Id: ann.Id})
	if err != nil || len(detail.Lists) != 2 {
		t.Fatalf("ann's lists = %+v, %v", detail, err)
	}

	all, err := cli.ListAudiences(ctx, &emailv1.ListAudiencesRequest{Kind: "list"})
	if err != nil || len(all.Audiences) != 2 {
		t.Fatalf("lists = %+v, %v", all, err)
	}
	if _, err := cli.DeleteAudience(ctx, &emailv1.DeleteAudienceRequest{Id: seg.Audience.Id}); err != nil {
		t.Fatal(err)
	}
	_, err = cli.GetAudience(ctx, &emailv1.GetAudienceRequest{Id: seg.Audience.Id})
	wantCode(t, "deleted audience", err, codes.NotFound)
}

func TestMarketingAdminImport(t *testing.T) {
	cli, _, confirms := marketingClient(t)
	ctx := t.Context()
	csv := []byte("Name,Email\nNew One,new1@y.test\nNew Two,new2@y.test\nAnn,ann@x.test\nBroken,not-an-address\n")

	prep, err := cli.PrepareImport(ctx, &emailv1.PrepareImportRequest{Csv: csv})
	if err != nil || prep.RowCount != 4 || prep.SuggestedMapping.EmailColumn != 1 || prep.SuggestedMapping.NameColumn != 0 || len(prep.Sample) != 4 {
		t.Fatalf("prepare = %+v, %v", prep, err)
	}
	review, err := cli.ReviewImport(ctx, &emailv1.ReviewImportRequest{Csv: csv, Mapping: prep.SuggestedMapping})
	if err != nil || review.NewCount != 2 || review.ExistingCount != 1 || review.InvalidCount != 1 || review.Problems[0].Reason != "invalid_email" {
		t.Fatalf("review = %+v, %v", review, err)
	}
	_, err = cli.CommitImport(ctx, &emailv1.CommitImportRequest{Csv: csv, Mapping: prep.SuggestedMapping})
	wantCode(t, "no consent", err, codes.InvalidArgument)

	done, err := cli.CommitImport(ctx, &emailv1.CommitImportRequest{
		Csv: csv, Mapping: prep.SuggestedMapping, Consent: &emailv1.Consent{Method: "form", Statement: "Asked for news"},
		Topics: []string{models.TopicOffersEvents}, NewListName: "Signups", ActorEmail: "op@ogen.test",
	})
	if err != nil || done.Created != 2 || done.Existing != 1 || done.ConfirmationsSent != 2 || done.ListId == "" || confirms.n != 2 {
		t.Fatalf("commit = %+v, %v", done, err)
	}
	pending := contactByEmail(t, cli, "new1@y.test")
	if pending.Status != "pending" || pending.Source != "import" || pending.Consent.GetMethod() != "form" || pending.Consent.GetBy() != "op@ogen.test" {
		t.Fatalf("imported = %+v", pending)
	}
	members, err := cli.CountContacts(ctx, &emailv1.CountContactsRequest{AudienceId: done.ListId})
	if err != nil || members.Total != 3 {
		t.Fatalf("list = %+v, %v", members, err)
	}
	seg, err := cli.CreateAudience(ctx, &emailv1.CreateAudienceRequest{Name: "S", Kind: "segment", Rules: &emailv1.Rules{}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = cli.CommitImport(ctx, &emailv1.CommitImportRequest{Csv: csv, Mapping: prep.SuggestedMapping, Consent: &emailv1.Consent{Method: "form", Statement: "x"}, ListId: seg.Audience.Id})
	wantCode(t, "import into a segment", err, codes.FailedPrecondition)
	_, err = cli.CommitImport(ctx, &emailv1.CommitImportRequest{Csv: csv, Mapping: prep.SuggestedMapping, Consent: &emailv1.Consent{Method: "form", Statement: "x"}, ListId: "nope"})
	wantCode(t, "import into unknown list", err, codes.NotFound)
}
