package bubbles

import (
	"os"
	"sort"
	"time"

	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gdkpixbuf/v2"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"whats-gtk/internal/logger"
	"whats-gtk/internal/media"
	"whats-gtk/internal/media/webpinfo"
)

const (
	// stickerSize is the largest edge, in pixels, stickers are decoded and shown at.
	stickerSize = 160

	// maxCachedFrames bounds how many decoded frames one sticker may keep
	// (~100 KB each at 160 px). It covers >99% of real WhatsApp stickers;
	// longer animations are decoded frame by frame instead.
	maxCachedFrames = 160

	// minFrameDelay mirrors what browsers do for zero/near-zero delays.
	minFrameDelay = 10 * time.Millisecond
)

// stickerFrame is one decoded animation frame. end is the cumulative time at
// which the frame stops being shown, measured from the start of the loop.
type stickerFrame struct {
	tex *gdk.Texture
	end time.Duration
}

type StickerBubble struct {
	*baseBubble
	picture           *gtk.Picture
	placeholder       *gtk.Box
	OnDownloadRequest func()
	filePath          string

	// Cached animation: every frame is decoded once and reused on each loop,
	// so playback allocates nothing.
	frames    []stickerFrame
	frameIdx  int
	animStart time.Time

	// Live animation, only for stickers with too many frames to cache: a new
	// texture is decoded per frame.
	liveIter *gdkpixbuf.PixbufAnimationIter

	tickHandle uint

	// currentTex is the static or live-frame texture this bubble created and
	// is displaying (cached frames are tracked through frames instead).
	currentTex       *gdk.Texture
	currentTexSource logger.TextureSource

	loaded       bool
	previewShown bool
}

func NewStickerBubble(name string, preview, thumb *gdk.Texture, isSelf bool, status, time string, avatar *gdk.Texture, realW, realH int, path string) (*StickerBubble, error) {
	overlay := gtk.NewOverlay()

	picture := gtk.NewPicture()
	picture.SetContentFit(gtk.ContentFitCover)
	picture.SetCanShrink(true)
	picture.AddCSSClass("message-sticker")

	placeholder := gtk.NewBox(gtk.OrientationVertical, 0)
	placeholder.AddCSSClass("sticker-placeholder")
	placeholder.SetSizeRequest(stickerSize, stickerSize)
	placeholder.SetHAlign(gtk.AlignCenter)
	placeholder.SetVAlign(gtk.AlignCenter)
	placeholder.SetHExpand(false)
	placeholder.SetVExpand(false)

	downloadIcon := gtk.NewImageFromIconName("folder-download-symbolic")
	downloadIcon.SetPixelSize(48)
	downloadIcon.SetVAlign(gtk.AlignCenter)
	downloadIcon.SetHAlign(gtk.AlignCenter)
	downloadIcon.SetVExpand(true)
	downloadIcon.SetHExpand(true)
	placeholder.Append(downloadIcon)

	overlay.SetChild(picture)
	overlay.AddOverlay(placeholder)

	// Alignment depends on whether it's in a bubble or not
	overlay.SetHAlign(gtk.AlignStart)
	overlay.SetVAlign(gtk.AlignStart)
	overlay.SetHExpand(false)
	overlay.SetVExpand(false)

	displayTex := preview
	if displayTex == nil {
		displayTex = thumb
	}

	if displayTex != nil {
		placeholder.Hide()
		picture.Show()
		picture.SetPaintable(displayTex)

		w, h := displayTex.Width(), displayTex.Height()
		if realW > 0 && realH > 0 {
			w, h = realW, realH
		}
		w, h = fitSticker(w, h)
		picture.SetSizeRequest(w, h)
		// Keep the placeholder the same size so releasing/reloading the
		// texture does not change the row height (and thus scroll position).
		placeholder.SetSizeRequest(w, h)
		overlay.SetSizeRequest(w, h)
	} else {
		picture.Hide()
		placeholder.Show()
		overlay.SetSizeRequest(stickerSize, stickerSize)
	}

	click := gtk.NewGestureClick()
	overlay.AddController(click)

	base, err := newBaseBubble(name, "[Sticker]", overlay, isSelf, false, status, time, avatar)
	if err != nil {
		return nil, err
	}

	sb := &StickerBubble{
		baseBubble:   base,
		picture:      picture,
		placeholder:  placeholder,
		filePath:     path,
		previewShown: displayTex != nil,
	}

	// Loading is driven by the message list's visibility pass (ListBox maps
	// every row, even far off-screen ones, so "map" is not a visibility
	// signal). Unmap still releases, e.g. when the chat is cleared.
	overlay.ConnectUnmap(func() {
		sb.ReleaseTexture()
	})

	click.ConnectPressed(func(n int, x, y float64) {
		if sb.OnDownloadRequest != nil {
			sb.OnDownloadRequest()
		}
	})

	return sb, nil
}

// fitSticker scales w×h down to fit within the sticker display size.
func fitSticker(w, h int) (int, int) {
	if fw, fh, ok := media.FitSize(w, h, stickerSize, stickerSize); ok {
		return fw, fh
	}
	return w, h
}

// loadAnimation decodes the sticker file at display size and shows it,
// animating it when it has several frames.
func (sb *StickerBubble) loadAnimation() {
	if sb.loaded || sb.filePath == "" {
		return
	}

	data, err := os.ReadFile(sb.filePath)
	if err != nil {
		return
	}

	loader := gdkpixbuf.NewPixbufLoader()
	media.FitLoaderSize(loader, stickerSize, stickerSize)
	if err := loader.Write(data); err != nil {
		_ = loader.Close()
		return
	}
	if err := loader.Close(); err != nil {
		return
	}

	anim := loader.Animation()
	if anim == nil || anim.IsStaticImage() {
		if pb := loader.Pixbuf(); pb != nil {
			sb.showOwnedTexture(gdk.NewTextureForPixbuf(pb), logger.TextureSourceStickerPreview)
			sb.loaded = true
		}
		return
	}

	if n := webpinfo.FrameCount(data); n > 1 && n <= maxCachedFrames {
		sb.startCachedAnimation(anim, n)
	} else {
		sb.startLiveAnimation(anim)
	}
}

// startCachedAnimation decodes all n frames once by stepping the animation
// iterator over a synthetic clock, then loops over them.
func (sb *StickerBubble) startCachedAnimation(anim *gdkpixbuf.PixbufAnimation, n int) {
	start := glib.NewTimeVal(0, 0)
	iter := anim.Iter(&start)

	frames := make([]stickerFrame, 0, n)
	var elapsed time.Duration
	for len(frames) < n {
		pb := iter.Pixbuf()
		if pb == nil {
			break
		}
		delayMs := iter.DelayTime()
		step := max(time.Duration(delayMs)*time.Millisecond, minFrameDelay)

		tex := gdk.NewTextureForPixbuf(pb)
		logger.TrackTextureAllocation(logger.TextureSourceStickerFrame, tex.Width(), tex.Height())
		elapsed += step
		frames = append(frames, stickerFrame{tex: tex, end: elapsed})

		if delayMs < 0 {
			break // last frame is shown forever
		}
		at := glib.NewTimeVal(int32(elapsed/time.Second), int32((elapsed%time.Second)/time.Microsecond))
		iter.Advance(&at)
	}
	if len(frames) == 0 {
		return
	}

	sb.frames = frames
	sb.frameIdx = 0
	sb.animStart = time.Now()
	sb.loaded = true
	sb.display(frames[0].tex)
	logger.TrackAnimationStart(len(frames))

	if len(frames) > 1 {
		sb.tickHandle = sb.picture.AddTickCallback(func(gtk.Widgetter, gdk.FrameClocker) bool {
			sb.showCachedFrame()
			return true
		})
	}
}

func (sb *StickerBubble) showCachedFrame() {
	if len(sb.frames) == 0 {
		return
	}
	total := sb.frames[len(sb.frames)-1].end
	pos := time.Since(sb.animStart) % total
	idx := sort.Search(len(sb.frames), func(i int) bool { return sb.frames[i].end > pos })
	if idx >= len(sb.frames) || idx == sb.frameIdx {
		return
	}
	sb.frameIdx = idx
	sb.picture.SetPaintable(sb.frames[idx].tex)
}

// startLiveAnimation plays an animation too long to cache, decoding a new
// texture whenever the frame changes. The allocations are reported to the
// logger (and through it to memreclaim), which keeps the garbage bounded.
func (sb *StickerBubble) startLiveAnimation(anim *gdkpixbuf.PixbufAnimation) {
	iter := anim.Iter(nil)
	pb := iter.Pixbuf()
	if pb == nil {
		return
	}

	sb.liveIter = iter
	sb.loaded = true
	sb.showOwnedTexture(gdk.NewTextureForPixbuf(pb), logger.TextureSourceStickerFrame)
	logger.TrackAnimationStart(1)

	sb.tickHandle = sb.picture.AddTickCallback(func(gtk.Widgetter, gdk.FrameClocker) bool {
		if sb.liveIter != nil && sb.liveIter.Advance(nil) {
			if pb := sb.liveIter.Pixbuf(); pb != nil {
				sb.showOwnedTexture(gdk.NewTextureForPixbuf(pb), logger.TextureSourceStickerFrame)
			}
		}
		return true
	})
}

// showOwnedTexture displays a texture this bubble created, replacing (and
// accounting for) the previous one.
func (sb *StickerBubble) showOwnedTexture(tex *gdk.Texture, source logger.TextureSource) {
	logger.TrackTextureAllocation(source, tex.Width(), tex.Height())
	sb.releaseOwnedTexture()
	sb.currentTex = tex
	sb.currentTexSource = source
	sb.display(tex)
}

func (sb *StickerBubble) releaseOwnedTexture() {
	if sb.currentTex != nil {
		logger.TrackTextureRelease(sb.currentTexSource, sb.currentTex.Width(), sb.currentTex.Height())
		sb.currentTex = nil
	}
}

func (sb *StickerBubble) display(tex *gdk.Texture) {
	// Stickers created without a preview have no size yet.
	if w, _ := sb.picture.SizeRequest(); w <= 0 {
		sb.picture.SetSizeRequest(fitSticker(tex.Width(), tex.Height()))
	}
	sb.picture.SetPaintable(tex)
	sb.placeholder.Hide()
	sb.picture.Show()
}

func (sb *StickerBubble) unloadAnimation() {
	// Remove the frame-clock callback first: it references this bubble and
	// would otherwise keep it (and its frames) alive.
	if sb.tickHandle != 0 {
		sb.picture.RemoveTickCallback(sb.tickHandle)
		sb.tickHandle = 0
	}

	if sb.frames != nil {
		logger.TrackAnimationStop(len(sb.frames))
		for _, f := range sb.frames {
			logger.TrackTextureRelease(logger.TextureSourceStickerFrame, f.tex.Width(), f.tex.Height())
		}
		sb.frames = nil
		sb.frameIdx = 0
	}
	if sb.liveIter != nil {
		logger.TrackAnimationStop(1)
		sb.liveIter = nil
	}
	sb.releaseOwnedTexture()

	sb.loaded = false
	sb.previewShown = false
	// Drop the widget's reference so the texture can be freed. When the file
	// is still on disk we keep the picture (empty for now) instead of showing
	// the download placeholder, which would be misleading.
	sb.picture.SetPaintable(nil)
	if sb.filePath != "" {
		sb.placeholder.Hide()
		sb.picture.Show()
	} else {
		sb.picture.Hide()
		sb.placeholder.Show()
	}
}

// ReleaseTexture drops the decoded sticker when it scrolls off-screen.
// Bubbles without a file path have no cheap way to rebuild, so they are kept.
func (sb *StickerBubble) ReleaseTexture() {
	if sb.filePath == "" {
		return
	}
	if !sb.loaded && !sb.previewShown {
		return
	}
	sb.unloadAnimation()
}

// ReloadTexture restores the sticker when it scrolls back into view.
func (sb *StickerBubble) ReloadTexture() {
	if sb.filePath == "" || sb.loaded {
		return
	}
	sb.loadAnimation()
}

func (sb *StickerBubble) UpdateImage(tex *gdk.Texture, path string) {
	sb.UpdateStickerImage(tex, path)
}

// UpdateStickerImage is called when the sticker file becomes available (e.g.
// after a download). tex is a static preview used only if the file cannot be
// decoded.
func (sb *StickerBubble) UpdateStickerImage(tex *gdk.Texture, path string) {
	sb.unloadAnimation()

	if path != "" {
		sb.filePath = path
	}
	sb.loadAnimation()

	if !sb.loaded && tex != nil {
		sb.showOwnedTexture(tex, logger.TextureSourceStickerPreview)
		sb.loaded = true
		w, h := fitSticker(tex.Width(), tex.Height())
		sb.picture.SetSizeRequest(w, h)
	}
}

func (sb *StickerBubble) MediaPath() string {
	return sb.filePath
}
