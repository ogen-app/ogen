package queues_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/jobs/queues"
)

// fakeAttachmentRepo returns a fixed attachment list (CON-122 media tests) and
// records SetPublisherMedia onto it.
type fakeAttachmentRepo struct {
	mu   sync.Mutex
	atts []models.PostAttachment
}

func (r *fakeAttachmentRepo) ListByPostID(context.Context, string) ([]models.PostAttachment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.atts), nil
}
func (r *fakeAttachmentRepo) SetPublisherMedia(_ context.Context, id, url string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.atts {
		if r.atts[i].ID == id {
			r.atts[i].PublisherMediaURL = url
			r.atts[i].PublisherMediaUploadedAt = &at
		}
	}
	return nil
}
func (r *fakeAttachmentRepo) ListByPostIDs(context.Context, []string) ([]models.PostAttachment, error) {
	return nil, nil
}
func (r *fakeAttachmentRepo) CoverKeysByPostIDs(context.Context, []string) (map[string]string, error) {
	return nil, nil
}
func (r *fakeAttachmentRepo) ListS3KeysByPostID(context.Context, string) ([]string, error) {
	return nil, nil
}
func (r *fakeAttachmentRepo) GetByID(context.Context, string) (*models.PostAttachment, error) {
	return nil, nil
}
func (r *fakeAttachmentRepo) Replace(context.Context, string, *models.PostAttachment) error {
	return nil
}
func (r *fakeAttachmentRepo) CreateAtNextPosition(context.Context, *models.PostAttachment) error {
	return nil
}
func (r *fakeAttachmentRepo) CreateFromPendingUpload(context.Context, *models.PostAttachment) error {
	return nil
}
func (r *fakeAttachmentRepo) Patch(context.Context, string, repository.AttachmentPatch) error {
	return nil
}
func (r *fakeAttachmentRepo) SetGeneratedAltText(context.Context, string, string) error {
	return nil
}
func (r *fakeAttachmentRepo) ReorderPositions(context.Context, string, []string) error { return nil }
func (r *fakeAttachmentRepo) Delete(context.Context, string) (bool, error)             { return false, nil }
func (r *fakeAttachmentRepo) SumSizeBytesInTenant(context.Context) (int64, error)      { return 0, nil }

// fakeStorage serves attachment bytes by key; other methods are no-ops.
type fakeStorage struct{ objects map[string][]byte }

func (s *fakeStorage) Upload(context.Context, string, io.Reader, int64, string) (string, error) {
	return "", nil
}
func (s *fakeStorage) Copy(context.Context, string, string) error { return nil }
func (s *fakeStorage) Delete(context.Context, string) error       { return nil }
func (s *fakeStorage) DeletePrefix(context.Context, string) error { return nil }
func (s *fakeStorage) PublicURL(string) string                    { return "" }
func (s *fakeStorage) PresignedGetURL(context.Context, string, time.Duration) (string, error) {
	return "", nil
}
func (s *fakeStorage) CacheableGetURL(context.Context, string, time.Duration, time.Duration) (string, error) {
	return "", nil
}
func (s *fakeStorage) PresignedPutURL(context.Context, string, string, time.Duration) (string, error) {
	return "", nil
}
func (s *fakeStorage) Head(context.Context, string) (*storage.ObjectInfo, error) {
	return &storage.ObjectInfo{}, nil
}
func (s *fakeStorage) Download(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.objects[key])), nil
}

// TestSubmitUploadsMediaWithAltText proves the media flow end-to-end: the
// worker uploads each attachment to Zernio (presign → PUT bytes) and the
// create-post body references the returned publicUrl with type + altText.
// altText goes out only for an image on a platform that takes alt text.
func TestSubmitUploadsMediaWithAltText(t *testing.T) {
	cases := []struct {
		name     string
		mime     string
		altCap   int
		wantType string
		wantAlt  bool
	}{
		{name: "image on alt-text platform", mime: "image/png", altCap: 1000, wantType: "image", wantAlt: true},
		{name: "image on platform without alt text", mime: "image/png", altCap: 0, wantType: "image"},
		{name: "video never carries alt text", mime: "video/mp4", altCap: 1000, wantType: "video"},
		{name: "pdf never carries alt text", mime: "application/pdf", altCap: 1000, wantType: "document"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uploaded, uploadedCT, m := submitOneAttachment(t, tc.mime, tc.altCap)
			if string(uploaded) != "BYTES" {
				t.Errorf("uploaded bytes = %q, want BYTES", uploaded)
			}
			if uploadedCT != tc.mime {
				t.Errorf("upload content-type = %q, want %s", uploadedCT, tc.mime)
			}
			if m["url"] != "https://cdn.zernio.test/one" || m["type"] != tc.wantType {
				t.Errorf("mediaItem wrong: %+v", m)
			}
			alt, has := m["altText"]
			if tc.wantAlt && alt != "a red bicycle" {
				t.Errorf("altText = %v, want %q", alt, "a red bicycle")
			}
			if !tc.wantAlt && has {
				t.Errorf("altText sent (%v), want omitted", alt)
			}
		})
	}
}

// submitOneAttachment publishes a LinkedIn post carrying one attachment with
// alt text, on a platform whose image alt-text cap is altCap, and returns the
// uploaded bytes, their content type and the single create-post mediaItem.
func submitOneAttachment(t *testing.T, mime string, altCap int) ([]byte, string, map[string]any) {
	t.Helper()
	stub := newStubZernio()
	defer stub.Close()

	var uploaded []byte
	var uploadedCT string
	stub.handle("POST", "/media/presign", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["filename"] == "" || body["contentType"] == "" {
			t.Errorf("presign missing filename/contentType: %v", body)
		}
		writeJSON(w, http.StatusOK, zernio.MediaPresign{
			UploadURL: stub.URL + "/up/one",
			PublicURL: "https://cdn.zernio.test/one",
			Key:       "k1",
			ExpiresIn: 3600,
		})
	})
	stub.handle("PUT", "/up/one", func(w http.ResponseWriter, r *http.Request) {
		uploaded, _ = io.ReadAll(r.Body)
		uploadedCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	})
	var submitBody zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&submitBody)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{
			ID: "z-1", Status: zernio.JobStatusScheduled,
		}})
	})

	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-1", Platform: "linkedin"}},
	})
	deps.Storage = &fakeStorage{objects: map[string][]byte{
		"post-attachments/post-1/att1": []byte("BYTES"),
	}}
	deps.PostAttachmentRepo = &fakeAttachmentRepo{atts: []models.PostAttachment{{
		ID: "att1", PostID: "post-1", Position: 0,
		MimeType: mime, SizeBytes: 5,
		S3Key: "post-attachments/post-1/att1", AltText: "a red bicycle",
	}}}
	post := seedScheduledPost(postRepo)
	post.Platform.ImageConstraints.MaxAltTextChars = altCap

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(submitBody.MediaItems) != 1 {
		t.Fatalf("mediaItems = %d, want 1", len(submitBody.MediaItems))
	}
	return uploaded, uploadedCT, submitBody.MediaItems[0]
}

// TestSubmitThreadBuildsThreadItems proves the CON-284 egress: a thread post is
// submitted with per-segment platformSpecificData.threadItems (each carrying its
// own content + media), the top-level content mirrors the root, and top-level
// mediaItems stays empty (media rides inside the segments).
func TestSubmitThreadBuildsThreadItems(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()

	// Presign echoes the requested filename into the public URL so we can tell
	// which uploaded object landed on which segment.
	stub.handle("POST", "/media/presign", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, http.StatusOK, zernio.MediaPresign{
			UploadURL: stub.URL + "/up",
			PublicURL: "https://cdn.zernio.test/" + body["filename"],
			Key:       body["filename"],
			ExpiresIn: 3600,
		})
	})
	stub.handle("PUT", "/up", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	var submitBody zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&submitBody)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{
			ID: "z-thr", Status: zernio.JobStatusScheduled,
		}})
	})

	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-x", Platform: "twitter"}},
	})
	deps.Storage = &fakeStorage{objects: map[string][]byte{
		"post-attachments/t-1/a.png": []byte("A"),
		"post-attachments/t-1/b.jpg": []byte("B"),
	}}
	// Media on segment 0 (a.png) and segment 1 (b.jpg).
	seg0, seg1 := 0, 1
	deps.PostAttachmentRepo = &fakeAttachmentRepo{atts: []models.PostAttachment{
		{ID: "att-a", PostID: "t-1", Position: 0, SegmentIndex: &seg0, MimeType: "image/png", SizeBytes: 1, S3Key: "post-attachments/t-1/a.png", AltText: "alpha"},
		{ID: "att-b", PostID: "t-1", Position: 1, SegmentIndex: &seg1, MimeType: "image/jpeg", SizeBytes: 1, S3Key: "post-attachments/t-1/b.jpg"},
	}}

	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID:               "t-1",
		PlatformID:       "81mUCmc2xsKd", // X (Twitter) Sqid → zernioID "twitter"
		PlatformPostType: models.PostTypeThread,
		Content:          "root msg\n\n---\n\nreply msg", // R2: content is the full thread body
		ThreadSegments:   models.ThreadSegments{{Content: "root msg"}, {Content: "reply msg"}},
		Status:           models.PostStatusScheduled,
		ScheduledAt:      &now,
		Platform: &models.Platform{ID: "81mUCmc2xsKd", Name: "X (Twitter)",
			ImageConstraints: models.ImageConstraints{MaxAltTextChars: 1000}},
	}
	postRepo.put(post)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}

	// Top-level content mirrors the root; top-level media is empty for a thread.
	if submitBody.Content != "root msg" {
		t.Errorf("top-level content = %q, want root mirror %q", submitBody.Content, "root msg")
	}
	if len(submitBody.MediaItems) != 0 {
		t.Errorf("top-level mediaItems = %d, want 0 (media rides in threadItems)", len(submitBody.MediaItems))
	}

	if len(submitBody.Platforms) != 1 || submitBody.Platforms[0].PlatformSpecificData == nil {
		t.Fatalf("expected one platform variant carrying platformSpecificData, got %+v", submitBody.Platforms)
	}
	items := submitBody.Platforms[0].PlatformSpecificData.ThreadItems
	if len(items) != 2 {
		t.Fatalf("threadItems = %d, want 2", len(items))
	}
	if items[0].Content != "root msg" || items[1].Content != "reply msg" {
		t.Errorf("threadItem contents wrong: %q / %q", items[0].Content, items[1].Content)
	}
	// Segment 0 carries a.png (with its altText); segment 1 carries b.jpg.
	if len(items[0].MediaItems) != 1 || items[0].MediaItems[0]["url"] != "https://cdn.zernio.test/a.png" || items[0].MediaItems[0]["altText"] != "alpha" {
		t.Errorf("segment 0 media wrong: %+v", items[0].MediaItems)
	}
	if len(items[1].MediaItems) != 1 || items[1].MediaItems[0]["url"] != "https://cdn.zernio.test/b.jpg" {
		t.Errorf("segment 1 media wrong: %+v", items[1].MediaItems)
	}
}

// TestSubmitThreadNilIndexMediaOnRoot proves CON-284 R2: an attachment with a
// NULL segment_index (the delimited-body flow's default) is published on the root
// message (threadItems[0]), not skipped.
func TestSubmitThreadNilIndexMediaOnRoot(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()

	stub.handle("POST", "/media/presign", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, http.StatusOK, zernio.MediaPresign{
			UploadURL: stub.URL + "/up",
			PublicURL: "https://cdn.zernio.test/" + body["filename"],
			Key:       body["filename"],
			ExpiresIn: 3600,
		})
	})
	stub.handle("PUT", "/up", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	var submitBody zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&submitBody)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-thr2", Status: zernio.JobStatusScheduled}})
	})

	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-x", Platform: "twitter"}},
	})
	deps.Storage = &fakeStorage{objects: map[string][]byte{"post-attachments/t-2/a.png": []byte("A")}}
	// No SegmentIndex set → nil → must land on the root.
	deps.PostAttachmentRepo = &fakeAttachmentRepo{atts: []models.PostAttachment{
		{ID: "att-a", PostID: "t-2", Position: 0, MimeType: "image/png", SizeBytes: 1, S3Key: "post-attachments/t-2/a.png"},
	}}

	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID:               "t-2",
		PlatformID:       "81mUCmc2xsKd",
		PlatformPostType: models.PostTypeThread,
		Content:          "root msg\n\n---\n\nreply msg",
		ThreadSegments:   models.ThreadSegments{{Content: "root msg"}, {Content: "reply msg"}},
		Status:           models.PostStatusScheduled,
		ScheduledAt:      &now,
		Platform:         &models.Platform{ID: "81mUCmc2xsKd", Name: "X (Twitter)"},
	}
	postRepo.put(post)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}

	items := submitBody.Platforms[0].PlatformSpecificData.ThreadItems
	if len(items) != 2 {
		t.Fatalf("threadItems = %d, want 2", len(items))
	}
	if len(items[0].MediaItems) != 1 || items[0].MediaItems[0]["url"] != "https://cdn.zernio.test/a.png" {
		t.Errorf("nil-index media: want on root (segment 0), got root=%+v reply=%+v", items[0].MediaItems, items[1].MediaItems)
	}
	if len(items[1].MediaItems) != 0 {
		t.Errorf("reply segment should have no media, got %+v", items[1].MediaItems)
	}
}

// TestSubmitFlattensSinglePostMarkdown proves CON-126 at the egress boundary: a
// single post's Markdown body is flattened to the plain text a caption shows
// before it reaches Zernio (which publishes the content verbatim), so **bold**
// and [links](url) never land literally on-platform. posts.content is untouched.
func TestSubmitFlattensSinglePostMarkdown(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	var submitBody zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&submitBody)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-md", Status: zernio.JobStatusScheduled}})
	})
	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-1", Platform: "linkedin"}},
	})
	now := time.Now().Add(-time.Minute).UTC()
	const raw = "**bold** and [Ogen](https://getogen.com)"
	post := &models.Post{
		ID:          "post-md",
		PlatformID:  "AXqWG7U2qnpt", // LinkedIn Sqid
		Content:     raw,
		Status:      models.PostStatusScheduled,
		ScheduledAt: &now,
		Platform:    &models.Platform{ID: "AXqWG7U2qnpt", Name: "LinkedIn"},
	}
	postRepo.put(post)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if want := "bold and Ogen (https://getogen.com)"; submitBody.Content != want {
		t.Errorf("submitted content = %q, want flattened %q", submitBody.Content, want)
	}
	if got, _ := postRepo.GetByID(t.Context(), post.ID); got.Content != raw {
		t.Errorf("stored content was rewritten by publish: %q, want %q", got.Content, raw)
	}
}

// TestSubmitFlattensThreadSegments proves the same egress flatten per thread
// message: each threadItem's content and the top-level root are the flattened
// plain-text form, matching the VisibleLen the per-message gate enforced.
func TestSubmitFlattensThreadSegments(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()
	var submitBody zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&submitBody)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-thr-md", Status: zernio.JobStatusScheduled}})
	})
	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-x", Platform: "twitter"}},
	})
	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID:               "t-md",
		PlatformID:       "81mUCmc2xsKd",
		PlatformPostType: models.PostTypeThread,
		Content:          "**Root** message\n\n---\n\nReply with [link](https://x.com)",
		ThreadSegments:   models.ThreadSegments{{Content: "**Root** message"}, {Content: "Reply with [link](https://x.com)"}},
		Status:           models.PostStatusScheduled,
		ScheduledAt:      &now,
		Platform:         &models.Platform{ID: "81mUCmc2xsKd", Name: "X (Twitter)"},
	}
	postRepo.put(post)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if want := "Root message"; submitBody.Content != want {
		t.Errorf("top-level content = %q, want flattened root %q", submitBody.Content, want)
	}
	items := submitBody.Platforms[0].PlatformSpecificData.ThreadItems
	if len(items) != 2 || items[0].Content != "Root message" || items[1].Content != "Reply with link (https://x.com)" {
		t.Errorf("thread items not flattened: %+v", items)
	}
}

// titledSubmitBody is the slice of the create-post body the title tests read:
// the raw top-level title (which must stay absent) and each variant's extras.
type titledSubmitBody struct {
	Title     *string `json:"title"`
	Platforms []struct {
		Data map[string]any `json:"platformSpecificData"`
	} `json:"platforms"`
}

// submitTitledPost publishes a titled post to platform and returns the
// create-post body Zernio received.
func submitTitledPost(t *testing.T, platform *models.Platform, zernioPlatform, title string) titledSubmitBody {
	t.Helper()
	stub := newStubZernio()
	defer stub.Close()
	var body titledSubmitBody
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-title", Status: zernio.JobStatusScheduled}})
	})
	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-1", Platform: zernioPlatform}},
	})
	now := time.Now().Add(-time.Minute).UTC()
	post := &models.Post{
		ID:          "post-title",
		PlatformID:  platform.ID,
		Title:       title,
		Content:     "The description",
		Status:      models.PostStatusScheduled,
		ScheduledAt: &now,
		Platform:    platform,
	}
	postRepo.put(post)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if len(body.Platforms) != 1 {
		t.Fatalf("platforms = %d, want 1", len(body.Platforms))
	}
	return body
}

// TestSubmitSendsTitleInPlatformSpecificData proves a YouTube post's title
// reaches Zernio where it is read — the variant's platformSpecificData — and
// not as a top-level field Zernio ignores.
func TestSubmitSendsTitleInPlatformSpecificData(t *testing.T) {
	youtube := &models.Platform{
		ID: "8S8bWQTG6qD", Name: "YouTube",
		TextConstraints: models.TextConstraints{MaxContentChars: 5000, MaxTitleChars: 100},
	}
	body := submitTitledPost(t, youtube, "youtube", "  My Video  ")

	if body.Title != nil {
		t.Errorf("top-level title sent: %q", *body.Title)
	}
	if got := body.Platforms[0].Data["title"]; got != "My Video" {
		t.Errorf("platformSpecificData.title = %v, want trimmed %q", got, "My Video")
	}
}

// TestSubmitDropsTitleForUntitledPlatform proves a platform with no title
// limit gets no title and, with nothing else to carry, no
// platformSpecificData key — its payload is unchanged.
func TestSubmitDropsTitleForUntitledPlatform(t *testing.T) {
	linkedin := &models.Platform{ID: "AXqWG7U2qnpt", Name: "LinkedIn"}
	body := submitTitledPost(t, linkedin, "linkedin", "Stray title")

	if body.Title != nil {
		t.Errorf("top-level title sent: %q", *body.Title)
	}
	if body.Platforms[0].Data != nil {
		t.Errorf("platformSpecificData sent for untitled platform: %v", body.Platforms[0].Data)
	}
}

// TestSubmitReusesRecordedUploads proves a retried submit reuses an
// attachment's recorded Zernio upload while Zernio still holds it, re-uploads
// one whose record is too old, keeps position order across the parallel
// uploads, and records each fresh upload for the next attempt.
func TestSubmitReusesRecordedUploads(t *testing.T) {
	stub := newStubZernio()
	defer stub.Close()

	var mu sync.Mutex
	var presigned []string
	stub.handle("POST", "/media/presign", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		presigned = append(presigned, body["filename"])
		mu.Unlock()
		writeJSON(w, http.StatusOK, zernio.MediaPresign{
			UploadURL: stub.URL + "/up",
			PublicURL: "https://cdn.zernio.test/new-" + body["filename"],
		})
	})
	stub.handle("PUT", "/up", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	var submitBody zernio.SubmitRequest
	stub.handle("POST", "/posts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&submitBody)
		writeJSON(w, http.StatusCreated, zernio.PostEnvelope{Post: zernio.Job{ID: "z-reuse", Status: zernio.JobStatusScheduled}})
	})

	deps, postRepo, _ := makeDeps(stub, map[string][]models.SocialAccount{
		"p_test": {{ID: "acc-1", Platform: "linkedin"}},
	})
	deps.Storage = &fakeStorage{objects: map[string][]byte{
		"k/a.png": []byte("A"), "k/b.png": []byte("B"), "k/c.png": []byte("C"),
	}}
	fresh := time.Now().Add(-time.Hour)
	stale := time.Now().Add(-8 * 24 * time.Hour)
	repo := &fakeAttachmentRepo{atts: []models.PostAttachment{
		{ID: "a", Position: 0, MimeType: "image/png", S3Key: "k/a.png",
			PublisherMediaURL: "https://cdn.zernio.test/old-a.png", PublisherMediaUploadedAt: &fresh},
		{ID: "b", Position: 1, MimeType: "image/png", S3Key: "k/b.png",
			PublisherMediaURL: "https://cdn.zernio.test/old-b.png", PublisherMediaUploadedAt: &stale},
		{ID: "c", Position: 2, MimeType: "image/png", S3Key: "k/c.png"},
	}}
	deps.PostAttachmentRepo = repo
	post := seedScheduledPost(postRepo)

	proc := &queues.SubmitPostProcessor{Deps: deps}
	if err := proc.Process(t.Context(), queues.SubmitPostTask{PostID: post.ID}); err != nil {
		t.Fatalf("process: %v", err)
	}

	slices.Sort(presigned)
	if !slices.Equal(presigned, []string{"b.png", "c.png"}) {
		t.Errorf("uploaded %v, want only the stale and unrecorded files [b.png c.png]", presigned)
	}
	var urls []any
	for _, m := range submitBody.MediaItems {
		urls = append(urls, m["url"])
	}
	want := []any{"https://cdn.zernio.test/old-a.png", "https://cdn.zernio.test/new-b.png", "https://cdn.zernio.test/new-c.png"}
	if !slices.Equal(urls, want) {
		t.Errorf("mediaItems urls = %v, want %v", urls, want)
	}
	atts, _ := repo.ListByPostID(t.Context(), post.ID)
	if atts[2].PublisherMediaURL != "https://cdn.zernio.test/new-c.png" || atts[2].PublisherMediaUploadedAt == nil {
		t.Errorf("fresh upload not recorded: %+v", atts[2])
	}
}
