package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/usecase/brandsource"
	"github.com/ogen-app/ogen/src/usecase/ingest"
)

// maxAudioUploadBytes caps a direct-to-storage audio upload. Audio is
// large (an hour of speech is hundreds of MB), so the bytes never pass through
// the API — the client PUTs to a presigned URL and the size is enforced at
// finalize via Head against the authoritative object.
const maxAudioUploadBytes = 5 << 30 // 5 GiB

// audioPresignTTL bounds the presigned PUT URL handed to the client, and the GET
// URL Head uses. Long enough for a large upload over a slow link.
const audioUploadPresignTTL = 30 * time.Minute

// audioUploadMIMEs is the CON-282 accept list: audio extensions audio-service
// transcribes, mapped to the MIME stored in asset_files.mime_type and bound on
// the presigned PUT. The extension is advisory routing only — audio-service
// sniffs the container authoritatively.
var audioUploadMIMEs = map[string]string{
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
	".m4a":  "audio/mp4",
	".aac":  "audio/aac",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/opus",
	".flac": "audio/flac",
	".webm": "audio/webm",
	".aif":  "audio/aiff",
	".aiff": "audio/aiff",
}

// AudioIngestEnqueuer enqueues an audio-ingestion job in the caller's
// transaction. Implemented by *queues.Enqueuer; a narrow interface
// here keeps the handler off the jobs package.
type AudioIngestEnqueuer interface {
	EnqueueProcessAudioTx(ctx context.Context, tx *sql.Tx, assetID, tenantID, originalName, mimeType, storageKey, runKey, pinnedModel string) error
}

// errNoFailedSegments aborts the Retry transaction when there is nothing to
// re-drive, so the reset/update roll back and the handler answers 409.
var errNoFailedSegments = errors.New("no failed segments to retry")

// AudioAssetsHandler serves the audio asset lifecycle: presigned
// direct upload, ingestion trigger, and the extraction status/transcript/retry
// surface. It is a focused sibling of AssetsHandler (CON-291 split), registered
// on the same /api/content-bank/assets group. A nil audioJobs (no
// AUDIO_SERVICE_ADDR) makes the write endpoints fail fast with 409.
type AudioAssetsHandler struct {
	repo        repository.AssetRepository
	fileRepo    repository.AssetFileRepository
	extractions repository.AudioExtractionRepository
	segments    repository.AudioSegmentRepository
	utterances  repository.UtteranceRepository
	storage     storage.Storage
	db          *bun.DB
	audioJobs   AudioIngestEnqueuer
	auth        fiber.Handler
	// limiter gates content_bank_assets at presign and media_storage_bytes at
	// finalize on the real uploaded size. Nil-safe.
	limiter *entitlements.Limiter
	// brandSources tags presigns sent with purpose=brand_source. Nil marks
	// them without the tag.
	brandSources *brandsource.Marker
}

// SetBrandSources binds the brand-source tagger.
func (h *AudioAssetsHandler) SetBrandSources(m *brandsource.Marker) *AudioAssetsHandler {
	h.brandSources = m
	return h
}

func NewAudioAssetsHandler(
	repo repository.AssetRepository,
	fileRepo repository.AssetFileRepository,
	extractions repository.AudioExtractionRepository,
	segments repository.AudioSegmentRepository,
	utterances repository.UtteranceRepository,
	store storage.Storage,
	db *bun.DB,
	audioJobs AudioIngestEnqueuer,
	auth fiber.Handler,
	limiter *entitlements.Limiter,
) *AudioAssetsHandler {
	return &AudioAssetsHandler{
		repo:        repo,
		fileRepo:    fileRepo,
		extractions: extractions,
		segments:    segments,
		utterances:  utterances,
		storage:     store,
		db:          db,
		audioJobs:   audioJobs,
		auth:        auth,
		limiter:     limiter,
	}
}

func (h *AudioAssetsHandler) Register(app *fiber.App) {
	g := app.Group("/api/content-bank/assets")
	g.Post("/audio/presign", h.auth, h.Presign)
	g.Post("/audio/finalize", h.auth, h.Finalize)
	g.Post("/:id/audio/extract", h.auth, h.Extract)
	g.Get("/:id/audio", h.auth, h.Status)
	g.Get("/:id/audio/transcript", h.auth, h.Transcript)
	g.Post("/:id/audio/retry", h.auth, h.Retry)
	g.Post("/:id/audio/reextract", h.auth, h.Reextract)
}

// configured reports whether audio ingestion is wired (service + storage + db).
func (h *AudioAssetsHandler) configured() bool {
	return h.audioJobs != nil && h.storage != nil && h.db != nil
}

type presignAudioRequest struct {
	Filename    string `json:"filename"     validate:"required"`
	ContentType string `json:"content_type"`
	// Purpose brand_source tags the asset "Brand source" and keeps it out of
	// automatic analysis.
	Purpose string `json:"purpose"`
	// IdeasOff creates the asset with ideas turned off: it is never analysed,
	// so it produces no ideas.
	IdeasOff bool `json:"ideas_off"`
}

type presignAudioResponse struct {
	Asset      *models.Asset     `json:"asset"`
	UploadURL  string            `json:"upload_url"`
	StorageKey string            `json:"storage_key"`
	Method     string            `json:"method"`
	Headers    map[string]string `json:"headers"`
}

// Presign godoc
// @Summary      Presign an audio upload
// @Description  Step 1 of 3 of audio ingestion (CON-282): mints a pending `AUDIO` asset and returns a 30-minute presigned PUT. The client PUTs the bytes straight to object storage with the returned `method` + `headers` (the Content-Type is bound into the signature), then calls `POST /audio/finalize`. Accepted: mp3, wav, m4a, aac, ogg/oga, opus, flac, webm, aif/aiff (max 5 GiB, enforced at finalize).
// @Description  Gated by the content_bank_assets tier limit (402 `entitlement_exceeded`).
// @Tags         content-bank
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        body  body      presignAudioRequest  true  "Original filename (drives format + title)"
// @Success      201   {object}  presignAudioResponse
// @Failure      400   {object}  map[string]string  "unsupported audio type"
// @Failure      401   {object}  map[string]string
// @Failure      402   {object}  map[string]any     "content_bank_assets limit reached"
// @Failure      409   {object}  map[string]string  "audio ingestion is not configured"
// @Router       /api/content-bank/assets/audio/presign [post]
func (h *AudioAssetsHandler) Presign(c *fiber.Ctx) error {
	if !h.configured() {
		return fiber.NewError(fiber.StatusConflict, "audio ingestion is not configured")
	}
	var req presignAudioRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	ext := strings.ToLower(filepath.Ext(req.Filename))
	mime, ok := audioUploadMIMEs[ext]
	if !ok {
		return fiber.NewError(fiber.StatusBadRequest, "unsupported audio type — accepted: mp3, wav, m4a, aac, ogg, opus, flac, webm, aiff")
	}

	// Presign mints a content_bank_assets row, so gate it like
	// /upload does. The bytes aren't known yet — finalize gates storage.
	assetQuota, err := requireQuota(c, h.limiter, "content_bank_assets")
	if err != nil {
		return err
	}

	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	mark, err := brandSourceMark(c, h.brandSources, strings.TrimSpace(req.Purpose), session.UserID)
	if err != nil {
		return err
	}
	id, err := models.NewID()
	if err != nil {
		return err
	}
	fileID, err := models.NewID()
	if err != nil {
		return err
	}

	storageKey := fmt.Sprintf("assets/%s/original%s", id, ext)
	fullKey := storage.TenantKey(reqCtx(c), storageKey)
	uploadURL, err := h.storage.PresignedPutURL(reqCtx(c), fullKey, mime, audioUploadPresignTTL)
	if err != nil {
		return err
	}

	audioType := models.AssetTypeAudio
	title := strings.TrimSuffix(filepath.Base(req.Filename), filepath.Ext(req.Filename))
	asset := &models.Asset{
		ID:        id,
		Title:     title,
		Content:   "", // process_audio writes the transcript here on completion
		Status:    models.AssetStatusPending,
		Type:      &audioType,
		IdeasOff:  req.IdeasOff,
		TagIDs:    models.StringSlice{},
		Tags:      []models.Tag{},
		CreatedBy: session.UserID,
	}
	if mark != nil {
		mark.Apply(asset)
	}
	// A size-0 file row records the pending original so the object key is known
	// at finalize (real size is stamped there via Head). Written with the asset
	// atomically; an abandoned upload leaves only a harmless pending asset.
	file := &models.AssetFile{
		ID:           fileID,
		AssetID:      id,
		OriginalName: filepath.Base(req.Filename),
		MimeType:     mime,
		SizeBytes:    0,
		S3Key:        fullKey,
	}
	svc := &ingest.Service{DB: h.db, Assets: h.repo, Files: h.fileRepo}
	if _, err := svc.Create(reqCtx(c), ingest.NewAsset{Asset: asset, File: file}); err != nil {
		return err
	}
	assetQuota.dispatch(reqCtx(c))

	return c.Status(fiber.StatusCreated).JSON(presignAudioResponse{
		Asset:      asset,
		UploadURL:  uploadURL,
		StorageKey: storageKey,
		Method:     fiber.MethodPut,
		Headers:    map[string]string{fiber.HeaderContentType: mime},
	})
}

type finalizeAudioRequest struct {
	AssetID string `json:"asset_id" validate:"required"`
	// PinnedModel optionally overrides the configured transcription model for this run.
	PinnedModel string `json:"model"`
}

// Finalize godoc
// @Summary      Finalize an audio upload
// @Description  Step 3 of 3: confirms the PUT object (size + 5 GiB cap), then enqueues the first transcription run atomically. Idempotent (deterministic run_key). The asset then moves `pending` → `processing` → `ready`/`partial`/`failed`; poll `GET /{id}/audio`. On completion the transcript becomes the asset's `content` and time-anchored chunks (`GET /{id}/chunks`).
// @Description  Gated by the media_storage_bytes tier limit on the uploaded size (402 `entitlement_exceeded`).
// @Tags         content-bank
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        body  body      finalizeAudioRequest  true  "Asset to finalize (+ optional model pin)"
// @Success      200   {object}  models.Asset
// @Failure      400   {object}  map[string]string  "no pending upload, or the object isn't there yet"
// @Failure      401   {object}  map[string]string
// @Failure      402   {object}  map[string]any     "media_storage_bytes limit reached"
// @Failure      404   {object}  map[string]string
// @Failure      409   {object}  map[string]string  "audio ingestion is not configured"
// @Failure      413   {object}  map[string]string  "over the 5 GiB cap"
// @Router       /api/content-bank/assets/audio/finalize [post]
func (h *AudioAssetsHandler) Finalize(c *fiber.Ctx) error {
	if !h.configured() {
		return fiber.NewError(fiber.StatusConflict, "audio ingestion is not configured")
	}
	var req finalizeAudioRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}

	asset, err := h.repo.GetByID(reqCtx(c), req.AssetID)
	if err != nil || asset.Type == nil || *asset.Type != models.AssetTypeAudio {
		return fiber.NewError(fiber.StatusNotFound, "audio asset not found")
	}
	if err := h.prepareAndEnqueue(c, asset, "run-1", req.PinnedModel); err != nil {
		return err
	}
	return c.JSON(asset)
}

// Extract godoc
// @Summary      Start audio transcription
// @Description  Starts the first transcription run when finalize didn't (e.g. audio-service was down). 409 when a run already exists — use retry or reextract.
// @Tags         content-bank
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string              true   "Asset Sqid"
// @Param        body  body      pinnedModelRequest  false  "Optional model pin"
// @Success      202   {object}  extractionEnqueuedResponse
// @Failure      400   {object}  map[string]string
// @Failure      401   {object}  map[string]string
// @Failure      404   {object}  map[string]string
// @Failure      409   {object}  map[string]string  "not configured, or a run already exists"
// @Router       /api/content-bank/assets/{id}/audio/extract [post]
func (h *AudioAssetsHandler) Extract(c *fiber.Ctx) error {
	if !h.configured() {
		return fiber.NewError(fiber.StatusConflict, "audio ingestion is not configured")
	}
	asset, err := h.loadAudioAsset(c)
	if err != nil {
		return err
	}
	if _, err := h.extractions.GetLatestByAsset(reqCtx(c), asset.ID); err == nil {
		return fiber.NewError(fiber.StatusConflict, "an extraction already exists — use retry or reextract")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var body struct {
		PinnedModel string `json:"model"`
	}
	_ = c.BodyParser(&body)
	if err := h.prepareAndEnqueue(c, asset, "run-1", body.PinnedModel); err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON(extractionEnqueuedResponse{AssetID: asset.ID, RunKey: "run-1", Status: "enqueued"})
}

// Reextract godoc
// @Summary      Re-transcribe audio
// @Description  Forces a fresh full run under a new run_key (optionally pinning a model). Prior chunks and transcript content are replaced on completion.
// @Tags         content-bank
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string              true   "Asset Sqid"
// @Param        body  body      pinnedModelRequest  false  "Optional model pin"
// @Success      202   {object}  extractionEnqueuedResponse
// @Failure      400   {object}  map[string]string
// @Failure      401   {object}  map[string]string
// @Failure      404   {object}  map[string]string
// @Failure      409   {object}  map[string]string  "audio ingestion is not configured"
// @Router       /api/content-bank/assets/{id}/audio/reextract [post]
func (h *AudioAssetsHandler) Reextract(c *fiber.Ctx) error {
	if !h.configured() {
		return fiber.NewError(fiber.StatusConflict, "audio ingestion is not configured")
	}
	asset, err := h.loadAudioAsset(c)
	if err != nil {
		return err
	}
	var body struct {
		PinnedModel string `json:"model"`
	}
	_ = c.BodyParser(&body)
	runID, err := models.NewID()
	if err != nil {
		return err
	}
	runKey := "run-" + runID
	if err := h.prepareAndEnqueue(c, asset, runKey, body.PinnedModel); err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON(extractionEnqueuedResponse{AssetID: asset.ID, RunKey: runKey, Status: "enqueued"})
}

// Retry godoc
// @Summary      Retry failed audio segments
// @Description  Re-drives only the failed segments of the latest run (same run_key) — completed segments are not reprocessed. Use after a `partial` run (`failure_code: extraction_partial`). 409 when there is nothing to retry.
// @Tags         content-bank
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Asset Sqid"
// @Success      202  {object}  extractionEnqueuedResponse
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string
// @Failure      409  {object}  map[string]string  "not configured, or no failed segments"
// @Router       /api/content-bank/assets/{id}/audio/retry [post]
func (h *AudioAssetsHandler) Retry(c *fiber.Ctx) error {
	if !h.configured() {
		return fiber.NewError(fiber.StatusConflict, "audio ingestion is not configured")
	}
	asset, err := h.loadAudioAsset(c)
	if err != nil {
		return err
	}
	ext, err := h.extractions.GetLatestByAsset(reqCtx(c), asset.ID)
	if err != nil {
		return notFound(err, "no extraction to retry")
	}
	if ext.Status == models.AudioExtractionStatusComplete {
		return fiber.NewError(fiber.StatusConflict, "extraction already complete — nothing to retry")
	}
	file, err := h.fileRepo.GetByAssetID(reqCtx(c), asset.ID)
	if err != nil || file == nil {
		return fiber.NewError(fiber.StatusBadRequest, "asset has no uploaded audio")
	}
	// CR8: re-validate the object size even on retry, before re-enqueueing.
	size, ferr := h.headWithinCap(reqCtx(c), file.S3Key)
	if ferr != nil {
		return ferr
	}

	// The segment reset, extraction status flip, and the River enqueue all commit
	// together (CR9): if the enqueue fails, the reset/update roll back, so the
	// extraction never lands in `transcribing` with no job behind it. A zero-reset
	// aborts the tx and maps to 409.
	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	err = h.db.RunInTx(reqCtx(c), nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewUpdate().Model((*models.AudioSegment)(nil)).
			Set("status = ?", models.AudioSegmentStatusPending).
			Set("failure_reason = ''").
			Set("updated_at = ?", now).
			Where("extraction_id = ?", ext.ID).
			Where("status = ?", models.AudioSegmentStatusFailed).
			Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNoFailedSegments
		}
		if _, err := tx.NewUpdate().Model((*models.AudioExtraction)(nil)).
			Set("status = ?", models.AudioExtractionStatusTranscribing).
			Set("failure_reason = ''").
			Set("failure_code = ''").
			Set("updated_at = ?", now).
			Where("id = ?", ext.ID).
			Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewUpdate().Model((*models.AssetFile)(nil)).
			Set("size_bytes = ?", size).
			Set("updated_at = ?", now).
			Where("asset_id = ?", asset.ID).
			Exec(ctx); err != nil {
			return err
		}
		return h.audioJobs.EnqueueProcessAudioTx(ctx, tx.Tx, asset.ID, session.TenantID, file.OriginalName, file.MimeType, relativeAudioKey(asset.ID, file.OriginalName), ext.RunKey, ext.TranscribeModel)
	})
	if errors.Is(err, errNoFailedSegments) {
		return fiber.NewError(fiber.StatusConflict, "no failed segments to retry")
	}
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusAccepted).JSON(extractionEnqueuedResponse{AssetID: asset.ID, RunKey: ext.RunKey, Status: "enqueued"})
}

type audioStatusResponse struct {
	Extraction *models.AudioExtraction `json:"extraction"`
	Segments   []models.AudioSegment   `json:"segments"`
}

// Status godoc
// @Summary      Get audio extraction
// @Description  Returns the latest transcription run (status, detected language, duration, cost, `failure_code`/`failure_reason`) with per-segment progress.
// @Tags         content-bank
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Asset Sqid"
// @Success      200  {object}  audioStatusResponse
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "not an AUDIO asset, or no extraction yet"
// @Router       /api/content-bank/assets/{id}/audio [get]
func (h *AudioAssetsHandler) Status(c *fiber.Ctx) error {
	asset, err := h.loadAudioAsset(c)
	if err != nil {
		return err
	}
	ext, err := h.extractions.GetLatestByAsset(reqCtx(c), asset.ID)
	if err != nil {
		return notFound(err, "no extraction for this asset")
	}
	segs, err := h.segments.ListByExtraction(reqCtx(c), ext.ID)
	if err != nil {
		return err
	}
	return c.JSON(audioStatusResponse{Extraction: ext, Segments: segs})
}

type transcriptEntry struct {
	StartMs    int64   `json:"start_ms"`
	EndMs      int64   `json:"end_ms"`
	Label      string  `json:"label"`
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"`
	Language   string  `json:"language"`
	IsSpeech   bool    `json:"is_speech"`
}

// transcriptResponse is an audio asset's raw transcript.
type transcriptResponse struct {
	AssetID    string            `json:"asset_id"`
	Transcript []transcriptEntry `json:"transcript"`
}

// Transcript godoc
// @Summary      Get audio transcript
// @Description  Returns the latest run's raw transcript in timeline order: every utterance (incl. non-speech spans, `is_speech: false`) with original-timeline `start_ms`/`end_ms`, an "M:SS" `label`, language and confidence. Empty until the asset has been transcribed. For the searchable, de-overlapped chunks use `GET /{id}/chunks`.
// @Tags         content-bank
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Asset Sqid"
// @Success      200  {object}  transcriptResponse
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string
// @Router       /api/content-bank/assets/{id}/audio/transcript [get]
func (h *AudioAssetsHandler) Transcript(c *fiber.Ctx) error {
	asset, err := h.loadAudioAsset(c)
	if err != nil {
		return err
	}
	ext, err := h.extractions.GetLatestByAsset(reqCtx(c), asset.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Asset exists but hasn't been transcribed yet — empty transcript.
			return c.JSON(transcriptResponse{AssetID: asset.ID, Transcript: []transcriptEntry{}})
		}
		return err
	}
	utts, err := h.utterances.ListByExtraction(reqCtx(c), ext.ID)
	if err != nil {
		return err
	}
	entries := make([]transcriptEntry, 0, len(utts))
	for i := range utts {
		u := &utts[i]
		entries = append(entries, transcriptEntry{
			StartMs:    u.StartMs,
			EndMs:      u.EndMs,
			Label:      formatAudioTimecode(u.StartMs),
			Text:       u.Text,
			Confidence: u.Confidence,
			Language:   u.Language,
			IsSpeech:   u.IsSpeech,
		})
	}
	return c.JSON(transcriptResponse{AssetID: asset.ID, Transcript: entries})
}

// prepareAndEnqueue is the shared trigger path for finalize/extract/reextract:
// it loads the asset's file row, enforces the upload-size cap via Head (CR8 —
// so an oversized object can never be enqueued by skipping finalize), persists
// the confirmed size, and enqueues the run — the size update and enqueue commit
// together. Callers shape their own response on success.
func (h *AudioAssetsHandler) prepareAndEnqueue(c *fiber.Ctx, asset *models.Asset, runKey, pinnedModel string) error {
	file, err := h.fileRepo.GetByAssetID(reqCtx(c), asset.ID)
	if err != nil || file == nil {
		return fiber.NewError(fiber.StatusBadRequest, "no pending upload for this asset — call presign first")
	}
	size, ferr := h.headWithinCap(reqCtx(c), file.S3Key)
	if ferr != nil {
		return ferr
	}
	// The uploaded bytes join the tenant's media_storage_bytes.
	// Only the growth over what the file row already records is new (0 on a
	// retry/reextract, whose size was stamped by the first finalize).
	var mediaQuota quotaHold
	if added := size - file.SizeBytes; added > 0 {
		if mediaQuota, err = requireQuotaAmount(c, h.limiter, "media_storage_bytes", added); err != nil {
			return err
		}
	}
	file.SizeBytes = size
	file.UpdatedAt = time.Now().UTC()
	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	storageKey := relativeAudioKey(asset.ID, file.OriginalName)
	if err := h.db.RunInTx(reqCtx(c), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewUpdate().Model(file).Column("size_bytes", "updated_at").WherePK().Exec(ctx); err != nil {
			return err
		}
		return h.audioJobs.EnqueueProcessAudioTx(ctx, tx.Tx, asset.ID, session.TenantID, file.OriginalName, file.MimeType, storageKey, runKey, pinnedModel)
	}); err != nil {
		return err
	}
	mediaQuota.dispatch(reqCtx(c))
	return nil
}

// headWithinCap confirms the uploaded object exists and is within the size cap,
// returning its size or a caller-facing 400/413. Enforced before every enqueue
// so the worker never probes an oversized object (CWE-400).
func (h *AudioAssetsHandler) headWithinCap(ctx context.Context, s3Key string) (int64, error) {
	info, err := h.storage.Head(ctx, s3Key)
	if err != nil || info == nil || info.Size == 0 {
		return 0, fiber.NewError(fiber.StatusBadRequest, "upload not found — PUT the file to upload_url before processing")
	}
	if info.Size > maxAudioUploadBytes {
		return 0, fiber.NewError(fiber.StatusRequestEntityTooLarge, fmt.Sprintf("audio exceeds the maximum size of %d GiB", maxAudioUploadBytes>>30))
	}
	return info.Size, nil
}

// loadAudioAsset loads the path :id asset, 404ing when it is missing or not an
// AUDIO asset (cross-tenant is already 404 via the repo scope).
func (h *AudioAssetsHandler) loadAudioAsset(c *fiber.Ctx) (*models.Asset, error) {
	asset, err := h.repo.GetByID(reqCtx(c), c.Params("id"))
	if err != nil || asset.Type == nil || *asset.Type != models.AssetTypeAudio {
		return nil, fiber.NewError(fiber.StatusNotFound, "audio asset not found")
	}
	return asset, nil
}

// relativeAudioKey rebuilds the tenant-relative object path presign wrote, from
// the asset id + the stored original filename's extension.
func relativeAudioKey(assetID, originalName string) string {
	return fmt.Sprintf("assets/%s/original%s", assetID, strings.ToLower(filepath.Ext(originalName)))
}

// formatAudioTimecode renders milliseconds as M:SS (or H:MM:SS past an hour) for
// transcript labels — the same shape process_audio stamps on chunk anchors.
func formatAudioTimecode(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	totalSec := ms / 1000
	hh := totalSec / 3600
	mm := (totalSec % 3600) / 60
	ss := totalSec % 60
	if hh > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hh, mm, ss)
	}
	return fmt.Sprintf("%d:%02d", mm, ss)
}
