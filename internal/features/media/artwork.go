package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"math"
	"strings"
)

const (
	DefaultArtworkMaxDimension = 256
	DefaultArtworkJPEGQuality  = 80
	MaxEncodedArtworkBytes     = 128 * 1024
)

// ProcessedArtwork holds a normalized, size-bounded cover image ready for signaling.
type ProcessedArtwork struct {
	Hash     string
	MimeType string
	Data     string
}

// ProcessArtwork decodes base64 artwork bytes, downscales and transcodes to a compact JPEG,
// and returns its SHA-256 hex digest, MIME type, and base64 payload.
func ProcessArtwork(rawB64, rawMime string) (ProcessedArtwork, error) {
	trimmed := strings.TrimSpace(rawB64)
	if trimmed == "" {
		return ProcessedArtwork{}, nil
	}

	rawBytes, err := decodeBase64Flexible(trimmed)
	if err != nil {
		return ProcessedArtwork{}, fmt.Errorf("decode artwork base64: %w", err)
	}
	if len(rawBytes) == 0 {
		return ProcessedArtwork{}, nil
	}

	outBytes, outMime, err := transcodeArtwork(rawBytes, rawMime, DefaultArtworkMaxDimension, DefaultArtworkJPEGQuality)
	if err != nil {
		return ProcessedArtwork{}, err
	}
	if len(outBytes) == 0 {
		return ProcessedArtwork{}, errors.New("transcoded artwork is empty")
	}
	if len(outBytes) > MaxEncodedArtworkBytes {
		return ProcessedArtwork{}, fmt.Errorf("artwork size %d bytes exceeds limit %d", len(outBytes), MaxEncodedArtworkBytes)
	}

	sum := sha256.Sum256(outBytes)
	return ProcessedArtwork{
		Hash:     hex.EncodeToString(sum[:]),
		MimeType: outMime,
		Data:     base64.StdEncoding.EncodeToString(outBytes),
	}, nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if data, err := base64.StdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	if data, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	return nil, errors.New("invalid base64 data")
}

func transcodeArtworkFallback(raw []byte, rawMime string, maxDim, quality int) ([]byte, string, error) {
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		// If the input is already a small JPEG/PNG we cannot decode (unlikely), pass through if small enough.
		mime := strings.ToLower(strings.TrimSpace(rawMime))
		if (mime == "image/jpeg" || mime == "image/jpg" || mime == "image/png") && len(raw) <= MaxEncodedArtworkBytes {
			if mime == "image/jpg" {
				mime = "image/jpeg"
			}
			return raw, mime, nil
		}
		return nil, "", fmt.Errorf("decode artwork image: %w", err)
	}

	scaled := downscaleImage(img, maxDim)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: quality}); err != nil {
		return nil, "", fmt.Errorf("encode artwork jpeg: %w", err)
	}
	return buf.Bytes(), "image/jpeg", nil
}

func downscaleImage(src image.Image, maxDim int) image.Image {
	b := src.Bounds()
	srcW := b.Dx()
	srcH := b.Dy()
	if srcW <= 0 || srcH <= 0 || maxDim <= 0 {
		return src
	}

	dstW, dstH := srcW, srcH
	if srcW > maxDim || srcH > maxDim {
		if srcW >= srcH {
			dstW = maxDim
			dstH = max(1, int(math.Round(float64(srcH)*float64(maxDim)/float64(srcW))))
		} else {
			dstH = maxDim
			dstW = max(1, int(math.Round(float64(srcW)*float64(maxDim)/float64(srcH))))
		}
	}

	// Composite onto opaque black RGBA so transparent PNGs encode cleanly as JPEG,
	// using bilinear sampling when downscaling.
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if dstW == srcW && dstH == srcH {
		for y := 0; y < dstH; y++ {
			for x := 0; x < dstW; x++ {
				dst.Set(x, y, flattenAlphaOverBlack(src.At(b.Min.X+x, b.Min.Y+y)))
			}
		}
		return dst
	}

	scaleX := float64(srcW) / float64(dstW)
	scaleY := float64(srcH) / float64(dstH)
	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*scaleY - 0.5
		y0 := clampInt(int(math.Floor(sy)), 0, srcH-1)
		y1 := clampInt(y0+1, 0, srcH-1)
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		}

		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*scaleX - 0.5
			x0 := clampInt(int(math.Floor(sx)), 0, srcW-1)
			x1 := clampInt(x0+1, 0, srcW-1)
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			}

			c00 := flattenAlphaOverBlack(src.At(b.Min.X+x0, b.Min.Y+y0))
			c10 := flattenAlphaOverBlack(src.At(b.Min.X+x1, b.Min.Y+y0))
			c01 := flattenAlphaOverBlack(src.At(b.Min.X+x0, b.Min.Y+y1))
			c11 := flattenAlphaOverBlack(src.At(b.Min.X+x1, b.Min.Y+y1))

			r := bilerp(c00.R, c10.R, c01.R, c11.R, fx, fy)
			g := bilerp(c00.G, c10.G, c01.G, c11.G, fx, fy)
			bl := bilerp(c00.B, c10.B, c01.B, c11.B, fx, fy)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: bl, A: 255})
		}
	}
	return dst
}

func flattenAlphaOverBlack(c color.Color) color.RGBA {
	r, g, b, a := c.RGBA()
	if a == 0 {
		return color.RGBA{A: 255}
	}
	// c.RGBA() returns alpha-premultiplied 16-bit values; shifting by 8 composites over black.
	return color.RGBA{
		R: uint8(r >> 8),
		G: uint8(g >> 8),
		B: uint8(b >> 8),
		A: 255,
	}
}

func bilerp(c00, c10, c01, c11 uint8, fx, fy float64) uint8 {
	top := float64(c00)*(1-fx) + float64(c10)*fx
	bot := float64(c01)*(1-fx) + float64(c11)*fx
	v := math.Round(top*(1-fy) + bot*fy)
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
