package telegramconnect

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

func TestNormalizeChat(t *testing.T) {
	ok := map[string]string{
		"@ogen_updates":                   "@ogen_updates",
		"ogen_updates":                    "@ogen_updates",
		" https://t.me/ogen_updates/214 ": "@ogen_updates",
		"t.me/ogen_updates":               "@ogen_updates",
		"telegram.me/ogen_updates":        "@ogen_updates",
		"-1001234567890":                  "-1001234567890",
	}
	for in, want := range ok {
		got, err := NormalizeChat(in)
		if err != nil || got != want {
			t.Errorf("NormalizeChat(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "@a", "ogen updates", "https://example.com/x", "@1abc"} {
		if _, err := NormalizeChat(in); !errors.Is(err, ErrInvalidChat) {
			t.Errorf("NormalizeChat(%q) err = %v, want ErrInvalidChat", in, err)
		}
	}
}

type fakeZernio struct {
	direct     *zernio.TelegramChat
	directErr  error
	gotChatID  string
	code       *zernio.TelegramCode
	statuses   []*zernio.TelegramCodeStatus
	statusErr  error
	statusHits int
}

func (f *fakeZernio) TelegramConnectDirect(_ context.Context, _, chatID string) (*zernio.TelegramChat, error) {
	f.gotChatID = chatID
	return f.direct, f.directErr
}

func (f *fakeZernio) TelegramConnectCode(context.Context, string) (*zernio.TelegramCode, error) {
	return f.code, nil
}

func (f *fakeZernio) TelegramConnectStatus(context.Context, string) (*zernio.TelegramCodeStatus, error) {
	f.statusHits++
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	st := f.statuses[0]
	if len(f.statuses) > 1 {
		f.statuses = f.statuses[1:]
	}
	return st, nil
}

type fakePrep struct{}

func (fakePrep) Prepare(context.Context) (string, error) { return "profile-1", nil }

type fakeChats struct{ set map[string][2]string }

func (f *fakeChats) SetTelegramChat(_ context.Context, id, chatType, chatID string) (bool, error) {
	if f.set == nil {
		f.set = map[string][2]string{}
	}
	f.set[id] = [2]string{chatType, chatID}
	return true, nil
}
func (*fakeChats) SetPublishIssue(context.Context, string, string, time.Time) (bool, error) {
	return true, nil
}
func (*fakeChats) ClearPublishIssue(context.Context, string) error { return nil }
func (f *fakeChats) RememberChat(ctx context.Context, id, chatType, chatID string) error {
	_, err := f.SetTelegramChat(ctx, id, chatType, chatID)
	return err
}
func (*fakeChats) ApplyPendingChats(context.Context) error { return nil }

type fakeSessions struct {
	rows map[string]*models.ZernioConnectSession
}

func (f *fakeSessions) Create(_ context.Context, s *models.ZernioConnectSession) error {
	if f.rows == nil {
		f.rows = map[string]*models.ZernioConnectSession{}
	}
	c := *s
	f.rows[s.ID] = &c
	return nil
}
func (f *fakeSessions) Get(_ context.Context, id string) (*models.ZernioConnectSession, error) {
	s, ok := f.rows[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	c := *s
	return &c, nil
}
func (f *fakeSessions) Claim(_ context.Context, id string, notAfter, now time.Time) (bool, error) {
	s, ok := f.rows[id]
	if !ok || s.UpdatedAt.After(notAfter) {
		return false, nil
	}
	s.UpdatedAt = now
	return true, nil
}
func (f *fakeSessions) Delete(_ context.Context, id string) error {
	delete(f.rows, id)
	return nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newService(z *fakeZernio) (*Service, *fakeChats, *fakeSessions, *clock) {
	ch, ss := &fakeChats{}, &fakeSessions{}
	clk := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	return &Service{
		Zernio: z, Prepare: fakePrep{}, Chats: ch, Sessions: ss,
		NewSessionID: func() (string, error) { return "sess-1", nil },
		Now:          clk.now,
	}, ch, ss, clk
}

func TestDirect(t *testing.T) {
	z := &fakeZernio{direct: &zernio.TelegramChat{AccountID: "acc-1", Username: "ogen_updates", DisplayName: "Ogen Updates", ChatID: "@ogen_updates", ChatType: "channel"}}
	svc, chats, _, _ := newService(z)
	got, err := svc.Direct(tenantctx.With(t.Context(), "t1"), "t.me/ogen_updates")
	if err != nil {
		t.Fatal(err)
	}
	if z.gotChatID != "@ogen_updates" {
		t.Fatalf("chat sent = %q", z.gotChatID)
	}
	if got.ID != "acc-1" || got.ChatType != "channel" {
		t.Fatalf("account = %+v", got)
	}
	if chats.set["acc-1"] != [2]string{"channel", "@ogen_updates"} {
		t.Fatalf("chats = %v", chats.set)
	}
}

func TestDirectBotNotAdmin(t *testing.T) {
	svc, _, _, _ := newService(&fakeZernio{directErr: &zernio.APIError{Status: http.StatusBadRequest, Message: "bot not admin"}})
	if _, err := svc.Direct(tenantctx.With(t.Context(), "t1"), "@ogen_updates"); !errors.Is(err, ErrBotNotAdmin) {
		t.Fatalf("err = %v, want ErrBotNotAdmin", err)
	}
}

func TestCodeFlow(t *testing.T) {
	z := &fakeZernio{
		code: &zernio.TelegramCode{Code: "ZRN-7K2Q9F", BotUsername: "LateScheduleBot", ExpiresAt: time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)},
		statuses: []*zernio.TelegramCodeStatus{
			{Status: zernio.TelegramCodePending},
			{Status: zernio.TelegramCodeConnected, Chat: &zernio.TelegramChat{AccountID: "acc-2", ChatID: "-100777", ChatType: "supergroup", DisplayName: "Ogen Beta"}},
		},
	}
	svc, chats, sessions, clk := newService(z)
	ctx := tenantctx.With(t.Context(), "t1")

	code, err := svc.StartCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if code.ID != "sess-1" || code.Code != "ZRN-7K2Q9F" || code.BotUsername != "LateScheduleBot" {
		t.Fatalf("code = %+v", code)
	}

	st, err := svc.PollCode(ctx, "sess-1")
	if err != nil || st.Status != zernio.TelegramCodePending {
		t.Fatalf("first poll = %+v, %v", st, err)
	}
	// A poll within 3s answers from the session without asking Zernio.
	clk.t = clk.t.Add(time.Second)
	if _, err := svc.PollCode(ctx, "sess-1"); err != nil || z.statusHits != 1 {
		t.Fatalf("throttled poll: hits = %d, err = %v", z.statusHits, err)
	}
	clk.t = clk.t.Add(3 * time.Second)
	st, err = svc.PollCode(ctx, "sess-1")
	if err != nil || st.Status != zernio.TelegramCodeConnected || st.Account.ID != "acc-2" {
		t.Fatalf("connected poll = %+v, %v", st, err)
	}
	if chats.set["acc-2"] != [2]string{"supergroup", "-100777"} {
		t.Fatalf("chat = %v", chats.set["acc-2"])
	}
	if len(sessions.rows) != 0 {
		t.Fatal("session left behind")
	}
}

func TestPollOtherTenantAndExpired(t *testing.T) {
	z := &fakeZernio{
		code:     &zernio.TelegramCode{Code: "ZRN-1"},
		statuses: []*zernio.TelegramCodeStatus{{Status: zernio.TelegramCodeExpired}},
	}
	svc, _, sessions, _ := newService(z)
	if _, err := svc.StartCode(tenantctx.With(t.Context(), "t1")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PollCode(tenantctx.With(t.Context(), "t2"), "sess-1"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("other tenant err = %v", err)
	}
	if _, err := svc.PollCode(tenantctx.With(t.Context(), "t1"), "sess-1"); !errors.Is(err, ErrCodeExpired) {
		t.Fatalf("expired err = %v", err)
	}
	if len(sessions.rows) != 0 {
		t.Fatal("expired session left behind")
	}
}

func TestPollPastExpiryIsExpired(t *testing.T) {
	z := &fakeZernio{code: &zernio.TelegramCode{Code: "ZRN-2", ExpiresAt: time.Date(2026, 12, 8, 12, 15, 0, 0, time.UTC)}}
	svc, _, sessions, clk := newService(z)
	ctx := tenantctx.With(t.Context(), "t1")
	if _, err := svc.StartCode(ctx); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(15 * time.Minute)
	if _, err := svc.PollCode(ctx, "sess-1"); !errors.Is(err, ErrCodeExpired) {
		t.Fatalf("err = %v, want ErrCodeExpired", err)
	}
	if z.statusHits != 0 || len(sessions.rows) != 0 {
		t.Fatalf("hits = %d, sessions = %d; want no Zernio call and the session gone", z.statusHits, len(sessions.rows))
	}
}
