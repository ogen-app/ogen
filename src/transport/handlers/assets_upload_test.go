package handlers_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/brandsource"
)

// pdfEnqueueCall captures one EnqueueProcessPDFTx invocation.
type pdfEnqueueCall struct {
	assetID, tenantID, originalName, mimeType string
}

// fakePDFEnqueuer records EnqueueProcessPDFTx calls so the PDF upload test can
// assert ingestion was enqueued — in the same tx as the insert — without a real
// River job table. It runs inside db.RunInTx and just no-ops on the tx.
type fakePDFEnqueuer struct {
	calls []pdfEnqueueCall
	err   error // when set, fails the enqueue (and so the surrounding tx)
}

func (f *fakePDFEnqueuer) EnqueueProcessPDFTx(_ context.Context, _ *sql.Tx, assetID, tenantID, originalName, mimeType string) error {
	f.calls = append(f.calls, pdfEnqueueCall{assetID, tenantID, originalName, mimeType})
	return f.err
}

// Serial: this suite pushes 10 MB and 50 MB bodies through the handler; under
// `-race -procs=2` those take ~10-15s and starve 1s-budget requests on the other
// proc, flaking unrelated specs' setup calls. Running the whole (Ordered) suite
// serially keeps the CPU hogs out of the parallel phase. (An individual Serial
// spec isn't allowed inside a non-Serial Ordered container, so the decorator
// goes on the container.)
var _ = Describe("AssetsHandler upload", Ordered, Serial, func() {
	var (
		app        *fiber.App
		db         *bun.DB
		authCookie *http.Cookie
		store      *stubStorage
		enq        *fakePDFEnqueuer
	)

	BeforeAll(func() {
		db = mustOpenTestDBWithMigrations()
	})

	BeforeEach(func() {
		app = fiber.New(fiber.Config{
			BodyLimit: 100 << 20,
			ErrorHandler: func(c *fiber.Ctx, err error) error {
				code := fiber.StatusInternalServerError
				if e, ok := err.(*fiber.Error); ok {
					code = e.Code
				}
				return c.Status(code).JSON(fiber.Map{"error": err.Error()})
			},
		})
		userRepo := repository.NewUserRepository(db)
		sessionRepo := repository.NewSessionRepository(db)
		settingRepo := repository.NewSettingRepository(db)
		tagRepo := repository.NewTagRepository(db)
		assetRepo := repository.NewAssetRepository(db, tagRepo, repository.NewAssetFileRepository(db))
		auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
		// Wire the real PDF ingestion path: object storage for original.pdf and a
		// recording enqueuer, plus the test DB for the insert+enqueue transaction.
		store = &stubStorage{returnURL: "https://pub.example.com/x", objects: map[string][]byte{}}
		enq = &fakePDFEnqueuer{}
		handlers.NewUsersHandler(db, userRepo, repository.NewAccountRepository(db), settingRepo, auth, nil, nil).Register(app)
		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
		handlers.NewAssetsHandler(assetRepo, repository.NewAssetFileRepository(db), repository.NewAssetImageRepository(db), store, db, enq, nil, nil, nil, nil, auth, nil, handlers.AssetsOptions{
			BrandSources: &brandsource.Marker{Tags: tagRepo},
		}).Register(app)

		seedTenantUser(db, "Admin", "up@example.com", "pw-password")

		loginBody, _ := json.Marshal(fiber.Map{"email": "up@example.com", "password": "pw-password"})
		loginReq := httptest.NewRequest("POST", "/api/sessions", bytes.NewReader(loginBody))
		loginReq.Header.Set("Content-Type", "application/json")
		loginResp, err := app.Test(loginReq)
		Expect(err).NotTo(HaveOccurred())
		cookies := loginResp.Cookies()
		Expect(cookies).To(HaveLen(1))
		authCookie = cookies[0]
	})

	AfterEach(func() {
		_, err := db.NewDelete().TableExpr("assets").Where("1 = 1").Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewDelete().TableExpr("sessions").Where("1 = 1").Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewDelete().TableExpr("users").Where("1 = 1").Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewDelete().TableExpr("accounts").Where("1 = 1").Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
	})

	buildMultipart := func(files []struct{ Name, Body string }) (*bytes.Buffer, string) {
		buf := &bytes.Buffer{}
		w := multipart.NewWriter(buf)
		for _, f := range files {
			fw, err := w.CreateFormFile("files", f.Name)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.Copy(fw, strings.NewReader(f.Body))
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(w.Close()).To(Succeed())
		return buf, w.FormDataContentType()
	}

	post := func(body *bytes.Buffer, ct string) *http.Response {
		req := httptest.NewRequest("POST", "/api/content-bank/assets/upload", body)
		req.Header.Set("Content-Type", ct)
		req.AddCookie(authCookie)
		resp, err := app.Test(req, -1)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}

	decode := func(resp *http.Response) []map[string]any {
		var out struct {
			Results []map[string]any `json:"results"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&out)).To(Succeed())
		return out.Results
	}

	It("creates assets from multiple .md files", func() {
		body, ct := buildMultipart([]struct{ Name, Body string }{
			{"first.md", "# Hello\n\nThis is the first asset.\n"},
			{"second.md", "- item 1\n- item 2\n"},
		})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(2))
		for _, r := range results {
			Expect(r["status"]).To(Equal("created"))
			Expect(r["asset_id"]).NotTo(BeEmpty())
			asset := r["asset"].(map[string]any)
			Expect(asset["type"]).To(Equal("MD"))
			Expect(asset["status"]).To(Equal(models.AssetStatusPending))
		}
		// Titles default to filename without extension.
		Expect(results[0]["filename"]).To(Equal("first.md"))
		Expect(results[0]["asset"].(map[string]any)["title"]).To(Equal("first"))
		Expect(results[1]["asset"].(map[string]any)["title"]).To(Equal("second"))
	})

	Describe("purpose=brand_source", func() {
		postWithPurpose := func(purpose string, files ...struct{ Name, Body string }) *http.Response {
			buf := &bytes.Buffer{}
			w := multipart.NewWriter(buf)
			Expect(w.WriteField("purpose", purpose)).To(Succeed())
			for _, f := range files {
				fw, err := w.CreateFormFile("files", f.Name)
				Expect(err).NotTo(HaveOccurred())
				_, err = io.Copy(fw, strings.NewReader(f.Body))
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(w.Close()).To(Succeed())
			return post(buf, w.FormDataContentType())
		}

		AfterEach(func() {
			_, err := db.NewDelete().TableExpr("tags").Where("1 = 1").Exec(context.Background())
			Expect(err).NotTo(HaveOccurred())
		})

		It("marks every file as a brand source and tags it once per workspace", func() {
			resp := postWithPurpose("brand_source",
				struct{ Name, Body string }{"voice.md", "# Our voice\n\nPlain words.\n"},
				struct{ Name, Body string }{"rules.md", "Never promise results.\n"},
			)
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			results := decode(resp)
			Expect(results).To(HaveLen(2))

			var tags []models.Tag
			Expect(db.NewSelect().Model(&tags).Scan(tenantctx.With(context.Background(), models.DefaultTenantID))).To(Succeed())
			Expect(tags).To(HaveLen(1))
			Expect(tags[0].Name).To(Equal(brandsource.TagName))

			for _, r := range results {
				var a models.Asset
				Expect(db.NewSelect().Model(&a).Where("id = ?", r["asset_id"]).
					Scan(tenantctx.With(context.Background(), models.DefaultTenantID))).To(Succeed())
				Expect(a.Origin).To(Equal(models.AssetOriginBrandDistill))
				Expect(a.OriginRef).NotTo(BeNil())
				Expect(a.OriginRef.Role).To(Equal(models.AssetRoleDocument))
				Expect([]string(a.TagIDs)).To(ConsistOf(tags[0].ID))
			}
		})

		It("leaves a plain upload unmarked", func() {
			resp := postWithPurpose("", struct{ Name, Body string }{"plain.md", "text\n"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			r := decode(resp)[0]
			Expect(r["asset"].(map[string]any)["origin"]).To(Equal(""))
		})

		It("rejects an unknown purpose before storing anything", func() {
			resp := postWithPurpose("ideas", struct{ Name, Body string }{"x.md", "text\n"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			n, err := db.NewSelect().TableExpr("assets").Count(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(BeZero())
		})
	})

	Describe("ideas_off", func() {
		postWithIdeasOff := func(value string, files ...struct{ Name, Body string }) *http.Response {
			buf := &bytes.Buffer{}
			w := multipart.NewWriter(buf)
			Expect(w.WriteField("ideas_off", value)).To(Succeed())
			for _, f := range files {
				fw, err := w.CreateFormFile("files", f.Name)
				Expect(err).NotTo(HaveOccurred())
				_, err = io.Copy(fw, strings.NewReader(f.Body))
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(w.Close()).To(Succeed())
			return post(buf, w.FormDataContentType())
		}

		It("creates every file with ideas off", func() {
			resp := postWithIdeasOff("true",
				struct{ Name, Body string }{"logo-notes.md", "Logo usage.\n"},
				struct{ Name, Body string }{"refs.md", "Reference only.\n"},
			)
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			for _, r := range decode(resp) {
				Expect(r["asset"].(map[string]any)["ideas_off"]).To(BeTrue())
				var a models.Asset
				Expect(db.NewSelect().Model(&a).Where("id = ?", r["asset_id"]).
					Scan(tenantctx.With(context.Background(), models.DefaultTenantID))).To(Succeed())
				Expect(a.IdeasOff).To(BeTrue())
			}
		})

		It("leaves ideas on when the field is false", func() {
			resp := postWithIdeasOff("false", struct{ Name, Body string }{"plain.md", "text\n"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			Expect(decode(resp)[0]["asset"].(map[string]any)["ideas_off"]).To(BeFalse())
		})

		It("rejects a value that isn't a boolean before storing anything", func() {
			resp := postWithIdeasOff("maybe", struct{ Name, Body string }{"x.md", "text\n"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			n, err := db.NewSelect().TableExpr("assets").Count(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(BeZero())
		})
	})

	It("rejects unsupported files per file but still processes good ones", func() {
		body, ct := buildMultipart([]struct{ Name, Body string }{
			// .bin is not in any accepted set (.txt now routes to document ingestion).
			{"bad.bin", "not markdown"},
			{"good.md", "hello"},
		})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(2))
		Expect(results[0]["status"]).To(Equal("failed"))
		Expect(results[0]["error"]).To(ContainSubstring(".md"))
		Expect(results[1]["status"]).To(Equal("created"))
	})

	It("rejects files over the size limit", func() {
		big := strings.Repeat("x", (10<<20)+1)
		body, ct := buildMultipart([]struct{ Name, Body string }{{"big.md", big}})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("failed"))
		Expect(results[0]["error"]).To(ContainSubstring("exceeds"))
	})

	It("creates an empty asset for an empty .md file", func() {
		body, ct := buildMultipart([]struct{ Name, Body string }{{"empty.md", ""}})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("created"))
		asset := results[0]["asset"].(map[string]any)
		Expect(asset["content"]).To(Equal(""))
		Expect(asset["type"]).To(Equal("MD"))
	})

	It("returns 400 with no files", func() {
		body, ct := buildMultipart(nil)
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
	})

	It("creates a PDF asset: stores original.pdf and enqueues ingestion (status=pending)", func() {
		// Minimal valid PDF magic header followed by a plausible body. The handler
		// checks the `%PDF` prefix and size, stores original.pdf to object storage,
		// then inserts the asset and enqueues the ingestion job in one transaction.
		// Real processing runs async in the worker.
		const pdfBody = "%PDF-1.4\n%...dummy body..."
		body, ct := buildMultipart([]struct{ Name, Body string }{
			{"report.pdf", pdfBody},
		})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("created"))
		asset := results[0]["asset"].(map[string]any)
		Expect(asset["type"]).To(Equal(models.AssetTypePDF))
		Expect(asset["status"]).To(Equal(models.AssetStatusPending))
		Expect(asset["title"]).To(Equal("report"))

		assetID := results[0]["asset_id"].(string)
		Expect(assetID).NotTo(BeEmpty())

		// The original PDF was stored under the tenant-scoped key before enqueue,
		// with the exact uploaded bytes (the worker re-reads it per attempt).
		var storedKey string
		for k := range store.objects {
			if strings.HasSuffix(k, "assets/"+assetID+"/original.pdf") {
				storedKey = k
			}
		}
		Expect(storedKey).NotTo(BeEmpty(), "original.pdf should be stored")
		Expect(store.objects[storedKey]).To(Equal([]byte(pdfBody)))

		// The ingestion job was enqueued for that asset, in the same tx.
		Expect(enq.calls).To(HaveLen(1))
		Expect(enq.calls[0].assetID).To(Equal(assetID))
		Expect(enq.calls[0].originalName).To(Equal("report.pdf"))
		Expect(enq.calls[0].mimeType).To(Equal("application/pdf"))
	})

	It("deletes the orphaned original.pdf when the insert/enqueue transaction fails", func() {
		// Force the tx to roll back after the blob upload by failing the enqueue.
		enq.err = errors.New("enqueue boom")
		body, ct := buildMultipart([]struct{ Name, Body string }{
			{"oops.pdf", "%PDF-1.4\n%orphan cleanup"},
		})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("failed"))
		Expect(results[0]["error"]).To(ContainSubstring("create asset"))

		// The upload ran (enqueue was reached inside the tx), but the rollback
		// must not leave original.pdf behind — the key is cleaned up.
		Expect(enq.calls).To(HaveLen(1))
		Expect(store.objects).To(BeEmpty(), "original.pdf must be cleaned up after tx failure")
	})

	It("rejects .pdf files failing the magic-byte sniff", func() {
		body, ct := buildMultipart([]struct{ Name, Body string }{
			{"fake.pdf", "this is not a PDF"},
		})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("failed"))
		Expect(results[0]["error"]).To(ContainSubstring("PDF"))
	})

	It("rejects .pdf files over 50 MB", func() {
		big := "%PDF-1.4\n" + strings.Repeat("x", (50<<20)+1)
		body, ct := buildMultipart([]struct{ Name, Body string }{{"huge.pdf", big}})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("failed"))
		Expect(results[0]["error"]).To(ContainSubstring("exceeds"))
	})

	It("rejects unknown extensions with a clear message", func() {
		// .bin is genuinely unknown (.txt now routes to document ingestion).
		body, ct := buildMultipart([]struct{ Name, Body string }{{"notes.bin", "plain text"}})
		resp := post(body, ct)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		results := decode(resp)
		Expect(results).To(HaveLen(1))
		Expect(results[0]["status"]).To(Equal("failed"))
		Expect(results[0]["error"]).To(ContainSubstring(".pdf"))
	})

	It("requires authentication", func() {
		body, ct := buildMultipart([]struct{ Name, Body string }{{"x.md", "x"}})
		req := httptest.NewRequest("POST", "/api/content-bank/assets/upload", body)
		req.Header.Set("Content-Type", ct)
		resp, err := app.Test(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(401))
	})
})
