package bubbles

import (
	"strings"

	"whats-gtk/internal/logger"
	"whats-gtk/internal/media"

	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

type ImageBubble struct {
	*baseBubble
	overlay           *gtk.Overlay
	picture           *gtk.Picture
	placeholder       *gtk.Box
	downloadBtn       *gtk.Box
	captionLabel      *gtk.Label
	OnDownloadRequest func()
	OnOpenRequest     func(path string)
	filePath          string
	thumb             *gdk.Texture
	fullTex           *gdk.Texture
	targetW, targetH  int
}

func NewImageBubble(name, text string, tex, thumb *gdk.Texture, isSelf bool, status, time string, avatar *gdk.Texture, realW, realH int) (*ImageBubble, error) {
	mainBox := gtk.NewBox(gtk.OrientationVertical, 5)

	overlay := gtk.NewOverlay()
	overlay.AddCSSClass("image-container")

	picture := gtk.NewPicture()
	picture.SetContentFit(gtk.ContentFitCover)
	picture.SetCanShrink(true)
	picture.AddCSSClass("message-image")

	placeholder := gtk.NewBox(gtk.OrientationVertical, 0)
	placeholder.AddCSSClass("image-placeholder")
	placeholder.SetHAlign(gtk.AlignFill)
	placeholder.SetVAlign(gtk.AlignFill)

	downloadBtn := gtk.NewBox(gtk.OrientationHorizontal, 0)
	downloadBtn.AddCSSClass("image-download-button")
	downloadBtn.SetHAlign(gtk.AlignCenter)
	downloadBtn.SetVAlign(gtk.AlignCenter)
	downloadBtn.SetHExpand(true)
	downloadBtn.SetVExpand(true)

	downloadIcon := gtk.NewImageFromIconName("folder-download-symbolic")
	downloadIcon.SetPixelSize(28)
	downloadIcon.SetVAlign(gtk.AlignCenter)
	downloadIcon.SetHAlign(gtk.AlignCenter)
	downloadBtn.Append(downloadIcon)

	// Determine target dimensions (never larger than the display cap).
	targetW, targetH := 240, 160
	if realW > 0 && realH > 0 {
		w, h := float64(realW), float64(realH)
		if w > media.MaxDisplaySize || h > media.MaxDisplaySize {
			ratio := float64(media.MaxDisplaySize) / w
			if h > w {
				ratio = float64(media.MaxDisplaySize) / h
			}
			w *= ratio
			h *= ratio
		}
		if w >= 120 && h >= 120 {
			targetW, targetH = int(w), int(h)
		}
	}

	displayTex := tex
	if displayTex == nil && thumb != nil {
		displayTex = thumb
	}

	if displayTex != nil {
		picture.SetPaintable(displayTex)
		picture.SetSizeRequest(targetW, targetH)
		picture.Show()
		overlay.SetChild(picture)
	} else {
		// No thumbnail and no full image -> show placeholder container
		picture.Hide()
		placeholder.Show()
		placeholder.SetSizeRequest(targetW, targetH)
		overlay.SetChild(placeholder)
	}

	overlay.AddOverlay(downloadBtn)
	if tex == nil {
		downloadBtn.Show()
	} else {
		downloadBtn.Hide()
	}

	overlay.SetHAlign(gtk.AlignStart)
	overlay.SetVAlign(gtk.AlignStart)

	mainBox.Append(overlay)

	var captionLabel *gtk.Label
	if text != "" {
		captionLabel = gtk.NewLabel("")
		captionLabel.SetMarkup(text)
		captionLabel.SetWrap(true)
		captionLabel.SetXAlign(0)
		captionLabel.AddCSSClass("image-caption")
		mainBox.Append(captionLabel)
	}

	click := gtk.NewGestureClick()
	overlay.AddController(click)

	content := "[Image]"
	if text != "" {
		content = text
	}
	base, err := newBaseBubble(name, content, mainBox, isSelf, true, status, time, avatar)

	if err != nil {
		return nil, err
	}

	ib := &ImageBubble{
		baseBubble:   base,
		overlay:      overlay,
		picture:      picture,
		placeholder:  placeholder,
		downloadBtn:  downloadBtn,
		captionLabel: captionLabel,
		thumb:        thumb,
		fullTex:      tex,
		targetW:      targetW,
		targetH:      targetH,
	}

	// Release the large decoded texture when the bubble is unmapped (chat
	// cleared or hidden). Reloading, and releasing while scrolled far
	// off-screen, is driven by the message list's visibility pass: ListBox
	// maps every row, so "map" does not mean "on screen".
	overlay.ConnectUnmap(func() { ib.ReleaseTexture() })

	if captionLabel != nil {
		captionLabel.ConnectActivateLink(func(uri string) bool {
			if strings.HasPrefix(uri, "mention:") {
				jid := strings.TrimPrefix(uri, "mention:")
				if base.onMentionClick != nil {
					base.onMentionClick(jid)
				}
				return true
			}
			return false
		})
	}

	click.ConnectPressed(func(n int, x, y float64) {
		if ib.filePath != "" {
			if ib.OnOpenRequest != nil {
				ib.OnOpenRequest(ib.filePath)
			}
		} else {
			if ib.OnDownloadRequest != nil {
				ib.OnDownloadRequest()
			}
		}
	})

	return ib, nil
}

// applyFullTexture shows tex as the main image, keeping the size request stable
// and dropping whichever texture was displayed before.
func (ib *ImageBubble) applyFullTexture(tex *gdk.Texture) {
	if tex == nil || ib.fullTex == tex {
		return
	}
	if ib.fullTex != nil {
		logger.TrackTextureRelease(logger.TextureSourceImage, ib.fullTex.Width(), ib.fullTex.Height())
	}
	ib.fullTex = tex
	ib.placeholder.Hide()
	if ib.downloadBtn != nil {
		ib.downloadBtn.Hide()
	}
	ib.picture.Show()
	ib.picture.SetPaintable(tex)
	if ib.overlay != nil {
		ib.overlay.SetChild(ib.picture)
	}
	logger.TrackTextureAllocation(logger.TextureSourceImage, tex.Width(), tex.Height())
}

func (ib *ImageBubble) UpdateImage(tex *gdk.Texture, path string) {
	if path != "" {
		ib.filePath = path
	}
	if tex == nil {
		return
	}
	ib.applyFullTexture(tex)

	w, h := float64(tex.Width()), float64(tex.Height())
	if w > media.MaxDisplaySize || h > media.MaxDisplaySize {
		ratio := float64(media.MaxDisplaySize) / w
		if h > w {
			ratio = float64(media.MaxDisplaySize) / h
		}
		w *= ratio
		h *= ratio
	}
	ib.targetW, ib.targetH = int(w), int(h)
	ib.picture.SetSizeRequest(ib.targetW, ib.targetH)
}

// ReleaseTexture drops the full-size texture, falling back to the small
// thumbnail (or an empty picture) so the widget keeps its reserved space.
func (ib *ImageBubble) ReleaseTexture() {
	if ib.fullTex == nil {
		return
	}
	if ib.thumb != nil {
		ib.picture.SetPaintable(ib.thumb)
	} else {
		ib.picture.SetPaintable(nil)
	}
	logger.TrackTextureRelease(logger.TextureSourceImage, ib.fullTex.Width(), ib.fullTex.Height())
	ib.fullTex = nil
}

// ReloadTexture re-decodes the full image at display size if it was released.
func (ib *ImageBubble) ReloadTexture() {
	if ib.fullTex != nil || ib.filePath == "" {
		return
	}
	tex := media.LoadTextureAtSize(ib.filePath, media.MaxDisplaySize, media.MaxDisplaySize)
	if tex == nil {
		return
	}
	ib.applyFullTexture(tex)
	ib.picture.SetSizeRequest(ib.targetW, ib.targetH)
}

func (ib *ImageBubble) SetFilePath(path string) {
	ib.filePath = path
}

func (ib *ImageBubble) MediaPath() string {
	return ib.filePath
}
