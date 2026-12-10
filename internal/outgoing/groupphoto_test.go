package outgoing

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"strings"
	"testing"
)

// A group photo comes from the folders files are sent from, with the same
// deny list, and becomes a square JPEG of at most GroupPhotoSide: the center
// of a wide image, an image smaller than that kept at its size.
func TestPrepareGroupPhoto(t *testing.T) {
	p, mk := fakeHome(t)
	wide := mk(`Pictures\gruppo.png`)
	// A 1600x800 image: red in the middle square, blue on the sides.
	img := image.NewRGBA(image.Rect(0, 0, 1600, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1600; x++ {
			c := color.RGBA{B: 255, A: 255}
			if x >= 400 && x < 1200 {
				c = color.RGBA{R: 255, A: 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wide, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	ph, err := PrepareGroupPhoto(p, wide)
	if err != nil {
		t.Fatal(err)
	}
	out, format, err := image.Decode(bytes.NewReader(ph.Data))
	if err != nil || format != "jpeg" {
		t.Fatalf("result is %s: %v", format, err)
	}
	if b := out.Bounds(); b.Dx() != GroupPhotoSide || b.Dy() != GroupPhotoSide {
		t.Fatalf("size %v, want %dx%d", b, GroupPhotoSide, GroupPhotoSide)
	}
	for _, x := range []int{2, GroupPhotoSide - 3} {
		if r, _, b, _ := out.At(x, GroupPhotoSide/2).RGBA(); r < 0xc000 || b > 0x4000 {
			t.Fatalf("pixel at x=%d is not from the middle square: r=%x b=%x", x, r, b)
		}
	}

	small := mk(`Desktop\logo.png`)
	writePNG(t, small, 300, 200)
	ph, err = PrepareGroupPhoto(p, small)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(ph.Data)); err != nil || cfg.Width != 200 || cfg.Height != 200 {
		t.Fatalf("small image became %dx%d: %v", cfg.Width, cfg.Height, err)
	}

	if _, err := PrepareGroupPhoto(p, mk(`Documents\notes.txt`)); err == nil || !strings.Contains(err.Error(), "is not a JPEG or PNG image") {
		t.Fatalf("text file: %v", err)
	}
	if _, err := PrepareGroupPhoto(p, mk(`Projects\foto.png`)); !errors.Is(err, ErrDenied) {
		t.Fatalf("outside the allowed folders: %v", err)
	}
	if _, err := PrepareGroupPhoto(p, mk(`Pictures\.ssh\id.png`)); !errors.Is(err, ErrDenied) {
		t.Fatalf("denied folder: %v", err)
	}
}
