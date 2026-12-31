package marketing

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type fakeImages struct {
	repository.EmailLibraryRepository
	bySHA map[string]*models.EmailImage
}

func (f *fakeImages) ImageBySHA(_ context.Context, sha string) (*models.EmailImage, error) {
	if im, ok := f.bySHA[sha]; ok {
		return im, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeImages) CreateImage(_ context.Context, im *models.EmailImage) error {
	f.bySHA[im.SHA256] = im
	return nil
}

type fakeStore struct{ uploads map[string][]byte }

func (f *fakeStore) Upload(_ context.Context, key string, r io.Reader, _ int64, _ string) (string, error) {
	b, err := io.ReadAll(r)
	f.uploads[key] = b
	return "", err
}

func pngOf(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(1, 1, color.Black)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadImage(t *testing.T) {
	repo, store := &fakeImages{bySHA: map[string]*models.EmailImage{}}, &fakeStore{uploads: map[string][]byte{}}
	lib := NewLibrary(repo, nil, store, "https://img.ogen.test/")

	wide, err := lib.UploadImage(t.Context(), pngOf(t, 2000, 1000), " A chart ", "op@ogen.test")
	if err != nil {
		t.Fatal(err)
	}
	if wide.Width != 1200 || wide.Height != 600 || wide.Alt != "A chart" || wide.ContentType != "image/png" {
		t.Errorf("scaled image = %+v", wide)
	}
	if wide.URL != "https://img.ogen.test/email/"+wide.SHA256+".png" || store.uploads[wide.StorageKey] == nil {
		t.Errorf("stored at %q, url %q", wide.StorageKey, wide.URL)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(store.uploads[wide.StorageKey]))
	if err != nil || cfg.Width != 1200 {
		t.Errorf("stored bytes are %dpx wide, %v", cfg.Width, err)
	}

	again, err := lib.UploadImage(t.Context(), pngOf(t, 2000, 1000), "", "")
	if err != nil || again != wide || len(store.uploads) != 1 {
		t.Errorf("the same bytes again stored another image: %+v, %v", again, err)
	}

	var anim bytes.Buffer
	pal := image.NewPaletted(image.Rect(0, 0, 1600, 10), color.Palette{color.White, color.Black})
	if err := gif.EncodeAll(&anim, &gif.GIF{Image: []*image.Paletted{pal, pal}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	g, err := lib.UploadImage(t.Context(), anim.Bytes(), "", "")
	if err != nil || g.Width != 1600 || !bytes.Equal(store.uploads[g.StorageKey], anim.Bytes()) {
		t.Errorf("a GIF wasn't kept as it is: %+v, %v", g, err)
	}

	for name, data := range map[string][]byte{
		// Under 5 MB on disk, but past the decoded size allowed.
		"too wide": pngOf(t, maxImageSide+1, 1),
		// A whole header whose pixel data is cut short.
		"truncated": func() []byte { b := pngOf(t, 300, 300); return b[:len(b)/2] }(),
		"svg":       []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`),
		"too big":   make([]byte, maxImageBytes+1),
		"no bytes":  nil,
	} {
		if _, err := lib.UploadImage(t.Context(), data, "", ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}

	off := NewLibrary(repo, nil, store, "")
	if _, err := off.UploadImage(t.Context(), pngOf(t, 10, 10), "", ""); !errors.Is(err, ErrImageHostOff) {
		t.Errorf("no public host: err = %v", err)
	}
}
