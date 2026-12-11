package handlers_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"strings"

	. "github.com/onsi/gomega"

	imageclient "github.com/ogen-app/ogen/src/transport/grpc/client/image"
)

// strippingImagePreparer is fakeImagePreparer whose PrepareAttachment really
// drops metadata: it decodes the staged original and re-encodes the pixels
// to the destination, as image-service does. err, when set, fails it.
type strippingImagePreparer struct {
	*fakeImagePreparer
	err error
}

func (f *strippingImagePreparer) PrepareAttachment(_ context.Context, opts imageclient.PrepareAttachmentOptions) (*imageclient.PrepareAttachmentResult, error) {
	Expect(opts.StripMetadata).To(BeTrue())
	if f.err != nil {
		return nil, f.err
	}
	raw := f.store.objects[strings.TrimPrefix(opts.SourceURL, "https://pub.example.com/signed/")]
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, nil); err != nil {
		return nil, err
	}
	f.store.objects[strings.TrimPrefix(opts.DestPutURL, "https://pub.example.com/put/")] = out.Bytes()
	b := img.Bounds()
	return &imageclient.PrepareAttachmentResult{
		Mime: "image/jpeg", SizeBytes: int64(out.Len()), Width: b.Dx(), Height: b.Dy(),
	}, nil
}

// racingStorage runs overtake once, just before the first delete of key,
// to let another finalize of the same upload win the race.
type racingStorage struct {
	*stubStorage
	key      string
	overtake func()
}

func (s *racingStorage) Delete(ctx context.Context, key string) error {
	if key == s.key && s.overtake != nil {
		run := s.overtake
		s.overtake = nil
		run()
	}
	return s.stubStorage.Delete(ctx, key)
}

// jpegWithGPS is a small JPEG carrying an EXIF segment with a GPS marker.
func jpegWithGPS() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{G: 200, A: 255})
	var enc bytes.Buffer
	Expect(jpeg.Encode(&enc, img, nil)).To(Succeed())
	payload := append([]byte("Exif\x00\x00"), []byte("GPSLatitude 50.45 GPSLongitude 30.52")...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	seg = append(seg, payload...)
	raw := enc.Bytes()
	// SOI, then the EXIF segment, then the rest of the encoded image.
	return append(append([]byte{0xFF, 0xD8}, seg...), raw[2:]...)
}
