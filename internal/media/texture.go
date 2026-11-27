// Package media provides helpers for decoding images at display size so that
// large files are never fully decoded into memory.
package media

import (
	"os"

	"whats-gtk/internal/memdiag"

	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gdkpixbuf/v2"
)

// MaxDisplaySize is the largest edge (in pixels) used when decoding chat media
// for on-screen display. Everything larger is downscaled during decoding.
const MaxDisplaySize = 300

// LoadTextureAtSize decodes the image file at path, scaling it to fit within
// maxW×maxH while preserving aspect ratio, and returns a GDK texture. Returns
// nil if the file cannot be read or decoded.
func LoadTextureAtSize(path string, maxW, maxH int) *gdk.Texture {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return TextureFromBytesAtSize(data, maxW, maxH)
}

// TextureFromBytesAtSize decodes encoded image bytes, scaling to fit within
// maxW×maxH (aspect ratio preserved). Returns nil when the data is empty or
// cannot be decoded.
func TextureFromBytesAtSize(data []byte, maxW, maxH int) *gdk.Texture {
	if len(data) == 0 {
		return nil
	}

	loader := gdkpixbuf.NewPixbufLoader()
	FitLoaderSize(loader, maxW, maxH)
	if err := loader.Write(data); err != nil {
		_ = loader.Close()
		return nil
	}
	if err := loader.Close(); err != nil {
		return nil
	}

	pb := loader.Pixbuf()
	if pb == nil {
		return nil
	}
	tex := gdk.NewTextureForPixbuf(pb)
	memdiag.TrackObject("texture.media", tex)
	return tex
}

// FitLoaderSize makes loader decode at a size that fits within maxW×maxH while
// keeping the aspect ratio. Images already small enough are left untouched.
// It must be called before the first Write: the size is chosen once the
// decoder knows the original dimensions, so the full-resolution image is
// never materialised. (Calling SetSize directly would force exactly
// maxW×maxH and distort non-square images.)
func FitLoaderSize(loader *gdkpixbuf.PixbufLoader, maxW, maxH int) {
	if maxW <= 0 || maxH <= 0 {
		return
	}
	loader.ConnectSizePrepared(func(width, height int) {
		if w, h, ok := FitSize(width, height, maxW, maxH); ok {
			loader.SetSize(w, h)
		}
	})
}

// FitSize scales width×height down to fit within maxW×maxH, preserving the
// aspect ratio. ok is false when no scaling is needed (or the input is
// degenerate).
func FitSize(width, height, maxW, maxH int) (w, h int, ok bool) {
	if width <= 0 || height <= 0 || (width <= maxW && height <= maxH) {
		return width, height, false
	}
	scale := min(float64(maxW)/float64(width), float64(maxH)/float64(height))
	w = max(1, int(float64(width)*scale+0.5))
	h = max(1, int(float64(height)*scale+0.5))
	return w, h, true
}
