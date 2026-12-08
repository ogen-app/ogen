package handlers

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func encoded(t *testing.T, w, h int, asPNG bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), A: 255})
		}
	}
	var buf bytes.Buffer
	var err error
	if asPNG {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCropImage(t *testing.T) {
	out, mime, err := cropImage(encoded(t, 300, 300, false), cropRequest{X: 50, Y: 0, Width: 200, Height: 300})
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("crop: %v %s", err, mime)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 200 || cfg.Height != 300 {
		t.Errorf("cropped size %dx%d (%v)", cfg.Width, cfg.Height, err)
	}

	if _, mime, err := cropImage(encoded(t, 300, 300, true), cropRequest{Width: 200, Height: 300}); err != nil || mime != "image/png" {
		t.Errorf("png: %v %s", err, mime)
	}

	for name, r := range map[string]cropRequest{
		"square":              {Width: 300, Height: 300},
		"leaves the image":    {X: 150, Width: 200, Height: 300},
		"negative offset":     {X: -1, Width: 200, Height: 300},
		"taller than the src": {Width: 240, Height: 360},
	} {
		if _, _, err := cropImage(encoded(t, 300, 300, false), r); !errors.Is(err, errBadRect) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	if _, _, err := cropImage([]byte("not an image"), cropRequest{Width: 2, Height: 3}); err == nil || errors.Is(err, errBadRect) {
		t.Errorf("garbage: %v", err)
	}
}

func TestCropImageRefusesAnimatedGIF(t *testing.T) {
	frame := image.NewPaletted(image.Rect(0, 0, 30, 30), palette.Plan9)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cropImage(buf.Bytes(), cropRequest{Width: 20, Height: 30}); err == nil {
		t.Error("an animated GIF was cropped")
	}
}
