package mcp

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
)

const (
	maxImageBytes   = 4 << 20
	maxDecodePixels = 50_000_000 // guards against PNG decompression bombs on shared hosts
)

// fitImage returns raw PNG bytes when within cap, or box-downscaled JPEG q80 otherwise.
func fitImage(raw []byte, cap int) (data []byte, mime string, w, h int, note string, err error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, "", 0, 0, "", fmt.Errorf("the device returned %d bytes that are not a decodable PNG", len(raw))
	}
	if len(raw) <= cap {
		return raw, "image/png", cfg.Width, cfg.Height, "", nil
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return nil, "", 0, 0, "", fmt.Errorf("the device returned a %dx%d PNG, too large to downscale here; capture it to a file on the device with wanctl_exec and fetch it instead", cfg.Width, cfg.Height)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", 0, 0, "", fmt.Errorf("the device returned a %d-byte PNG that could not be decoded to downscale: %w", len(raw), err)
	}
	scale := 1.0
	for range 8 {
		scale *= 0.7
		small := downscale(img, scale)
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, small, &jpeg.Options{Quality: 80}); err != nil {
			return nil, "", 0, 0, "", err
		}
		b := small.Bounds()
		if buf.Len() <= cap {
			return buf.Bytes(), "image/jpeg", b.Dx(), b.Dy(),
				fmt.Sprintf("downscaled from %dx%d and re-encoded as JPEG q80 to fit the %d MiB cap",
					cfg.Width, cfg.Height, cap>>20), nil
		}
		if b.Dx() <= 320 || b.Dy() <= 320 {
			break
		}
	}
	return nil, "", 0, 0, "", fmt.Errorf(
		"this screen does not fit in %d MiB even downscaled; capture it to a file on the device with wanctl_exec and fetch it instead", cap>>20)
}

func downscale(src image.Image, scale float64) *image.RGBA {
	b := src.Bounds()
	w := max(int(float64(b.Dx())*scale), 1)
	h := max(int(float64(b.Dy())*scale), 1)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0 := b.Min.Y + y*b.Dy()/h
		y1 := max(b.Min.Y+(y+1)*b.Dy()/h, y0+1)
		for x := range w {
			x0 := b.Min.X + x*b.Dx()/w
			x1 := max(b.Min.X+(x+1)*b.Dx()/w, x0+1)
			var r, g, bl, n uint32
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, _ := src.At(sx, sy).RGBA()
					r, g, bl, n = r+cr>>8, g+cg>>8, bl+cb>>8, n+1
				}
			}
			if n == 0 {
				n = 1
			}
			dst.Set(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(bl / n), 255})
		}
	}
	return dst
}
