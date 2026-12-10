package outgoing

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"path/filepath"
)

// GroupPhotoSide is the largest side of a group photo in pixels.
const GroupPhotoSide = 640

// maxPhotoPixels bounds the pixels decoded for a group photo.
const maxPhotoPixels = 50_000_000

// GroupPhoto is a group photo ready to set: a square JPEG.
type GroupPhoto struct {
	Data     []byte
	FileName string
}

// PrepareGroupPhoto opens path through the policy, like a file to send, and
// turns a JPEG or PNG image of up to 16 MB into a square JPEG: the center
// crop, scaled down to GroupPhotoSide.
func PrepareGroupPhoto(p Policy, path string) (*GroupPhoto, error) {
	o, err := p.Open(path)
	if err != nil {
		return nil, err
	}
	defer o.Close()
	name := filepath.Base(o.Final)
	limit := Limits[KindImage]
	switch {
	case o.Size == 0:
		return nil, fmt.Errorf("%s is empty", name)
	case o.Size > limit:
		return nil, fmt.Errorf("%s is %s: a group photo can be at most %s", name, mb(o.Size), mb(limit))
	}
	data, err := io.ReadAll(io.NewSectionReader(o.File, 0, limit+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %v", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s grew past %s while being read", name, mb(limit))
	}
	if sniff := http.DetectContentType(data); sniff != "image/jpeg" && sniff != "image/png" {
		return nil, fmt.Errorf("%s is not a JPEG or PNG image (detected %s)", name, sniff)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot read the image %s: %v", name, err)
	}
	if cfg.Width*cfg.Height > maxPhotoPixels {
		return nil, fmt.Errorf("%s is %dx%d pixels: a group photo can have at most %d million", name, cfg.Width, cfg.Height, maxPhotoPixels/1_000_000)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot read the image %s: %v", name, err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, downscale(centerSquare(img), GroupPhotoSide), &jpeg.Options{Quality: 85}); err != nil {
		return nil, fmt.Errorf("cannot convert %s: %v", name, err)
	}
	return &GroupPhoto{Data: buf.Bytes(), FileName: name}, nil
}

// centerSquare is the largest square in the middle of img.
func centerSquare(img image.Image) image.Image {
	b := img.Bounds()
	side := min(b.Dx(), b.Dy())
	x, y := b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2
	r := image.Rect(x, y, x+side, y+side)
	if s, ok := img.(interface {
		SubImage(image.Rectangle) image.Image
	}); ok {
		return s.SubImage(r)
	}
	out := image.NewRGBA(image.Rect(0, 0, side, side))
	for yy := 0; yy < side; yy++ {
		for xx := 0; xx < side; xx++ {
			out.Set(xx, yy, img.At(x+xx, y+yy))
		}
	}
	return out
}
