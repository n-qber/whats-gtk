package chat

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"whats-gtk/internal/memdiag"
	"whats-gtk/internal/memreclaim"
	"whats-gtk/internal/ui/chat/bubbles"
	"whats-gtk/internal/ui/gtkutil"

	coreglib "github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/diamondburned/gotk4/pkg/pango"
)

type MessageList struct {
	Widget             *gtk.Box
	ListBox            *gtk.ListBox
	ScrolledWindow     *gtk.ScrolledWindow
	PinnedMessageBar   *gtk.Box
	PinnedMessageLabel *gtk.Label
	LoadingSpinner     *gtk.Spinner

	MessageRows     map[string]bubbles.Bubble
	MessageListRows map[string]*gtk.ListBoxRow
	RowToMessageID  map[*gtk.ListBoxRow]string
	BubblesByJID    map[string][]bubbles.Bubble
	InsertIndex     int

	AudioPlayer *AudioPlayer

	// State
	IsLoadingOlder          bool
	NoMoreOlder             bool
	fillCheckScheduled      bool
	mediaCheckScheduled     bool
	IsSearching             bool
	KeyboardSelectedID      string
	QuoteJumpStack          []string
	PendingKeyboardSelectID string

	// stickToBottom keeps the view pinned to the newest message while the
	// content grows (layout, late-loading media). Only the user (or an
	// explicit jump to a message) releases it; it is restored whenever the
	// view reaches the bottom again.
	stickToBottom bool
	// pressInside, lastUserInput and lastInputKind tell user scrolling
	// apart from moves GTK makes on its own (focus scrolling, layout),
	// which must not release the pin.
	pressInside   bool
	lastUserInput time.Time
	lastInputKind string
	// layoutRepairs counts consecutive frames in which the list was drawn
	// at a stale scroll position (see checkLayout).
	layoutRepairs     int
	layoutRepairFrame int64

	// Selection mode state
	IsSelectionMode     bool
	SelectedIDs         map[string]bool
	SelectionBar        *gtk.Box
	SelectionCountLabel *gtk.Label
	SelectionCancelBtn  *gtk.Button
	SelectionForwardBtn *gtk.Button

	// Callbacks
	OnLoadOlder              func()
	OnLoadMessageRequest     func(id string)
	OnSearchResultClick      func(id string)
	OnDownloadMedia          func(id string)
	OnOpenImage              func(path string)
	OnSendReaction           func(id, emoji string)
	OnPinMessage             func(id string, pin bool, duration uint32)
	OnMentionClick           func(jid string)
	OnSendPollVote           func(msgID string, senderJID string, isFromMe bool, selectedOptions []string)
	OnReplyRequest           func(id, sender, content string)
	OnEditRequest            func(id, content string)
	OnForwardMessagesRequest func(ids []string)
	OnToggleFavoriteSticker  func(msgID, path string, isFav bool)
	IsStickerFavorite        func(id, path string) bool
	OnSendStickerFile        func(path string)
	OnRevokeMessage          func(id string)
	OnDeleteLocalMessage     func(id string)
	OnContextMenuClosed      func()
}

func NewMessageList() *MessageList {
	ml := &MessageList{
		Widget:          gtk.NewBox(gtk.OrientationVertical, 0),
		MessageRows:     make(map[string]bubbles.Bubble),
		MessageListRows: make(map[string]*gtk.ListBoxRow),
		RowToMessageID:  make(map[*gtk.ListBoxRow]string),
		BubblesByJID:    make(map[string][]bubbles.Bubble),
		SelectedIDs:     make(map[string]bool),
		InsertIndex:     -1,
		AudioPlayer:     NewAudioPlayer(),
		stickToBottom:   true,
	}

	// Pinned Message Bar
	ml.PinnedMessageBar = gtk.NewBox(gtk.OrientationHorizontal, 5)
	ml.PinnedMessageBar.AddCSSClass("pinned-message-bar")
	pinnedIcon := gtk.NewImageFromIconName("pin-symbolic")
	ml.PinnedMessageLabel = gtk.NewLabel("Pinned Message")
	ml.PinnedMessageLabel.SetXAlign(0)
	ml.PinnedMessageLabel.SetEllipsize(pango.EllipsizeEnd)
	ml.PinnedMessageBar.Append(pinnedIcon)
	ml.PinnedMessageBar.Append(ml.PinnedMessageLabel)
	ml.PinnedMessageBar.Hide()
	ml.Widget.Append(ml.PinnedMessageBar)

	// Selection Bar
	ml.SelectionBar = gtk.NewBox(gtk.OrientationHorizontal, 10)
	ml.SelectionBar.AddCSSClass("selection-bar")

	cancelBtn := gtk.NewButtonFromIconName("window-close-symbolic")
	cancelBtn.SetTooltipText("Cancelar seleção")
	cancelBtn.ConnectClicked(func() {
		ml.ExitSelectionMode()
	})
	ml.SelectionBar.Append(cancelBtn)
	ml.SelectionCancelBtn = cancelBtn

	countLabel := gtk.NewLabel("1 mensagem selecionada")
	countLabel.AddCSSClass("heading")
	countLabel.SetHExpand(true)
	countLabel.SetXAlign(0)
	ml.SelectionBar.Append(countLabel)
	ml.SelectionCountLabel = countLabel

	forwardBtn := gtk.NewButtonWithLabel("Encaminhar")
	forwardBtn.AddCSSClass("suggested-action")
	forwardBtn.ConnectClicked(func() {
		var selected []string
		for id, sel := range ml.SelectedIDs {
			if sel {
				selected = append(selected, id)
			}
		}
		if len(selected) > 0 && ml.OnForwardMessagesRequest != nil {
			ml.OnForwardMessagesRequest(selected)
		}
		ml.ExitSelectionMode()
	})
	ml.SelectionBar.Append(forwardBtn)
	ml.SelectionForwardBtn = forwardBtn

	ml.SelectionBar.Hide()
	ml.Widget.Append(ml.SelectionBar)

	// Loading Spinner
	ml.LoadingSpinner = gtk.NewSpinner()
	ml.LoadingSpinner.SetMarginTop(10)
	ml.LoadingSpinner.SetMarginBottom(10)
	ml.LoadingSpinner.SetHAlign(gtk.AlignCenter)
	ml.LoadingSpinner.Hide()
	ml.Widget.Append(ml.LoadingSpinner)

	// List Box
	ml.ListBox = gtk.NewListBox()
	ml.ListBox.SetName("message-list")
	ml.ListBox.SetSelectionMode(gtk.SelectionNone)

	// Scrolled Window
	ml.ScrolledWindow = gtk.NewScrolledWindow()
	ml.ScrolledWindow.SetVExpand(true)
	ml.ScrolledWindow.SetChild(ml.ListBox)
	ml.Widget.Append(ml.ScrolledWindow)

	// Events
	ml.ListBox.ConnectRowActivated(func(row *gtk.ListBoxRow) {
		if ml.IsSearching {
			for id, r := range ml.MessageListRows {
				if r == row {
					if ml.OnSearchResultClick != nil {
						ml.OnSearchResultClick(id)
					}
					break
				}
			}
		}
	})

	ml.ScrolledWindow.VAdjustment().ConnectValueChanged(func() {
		adj := ml.ScrolledWindow.VAdjustment()
		user := ml.userScrolling()
		if ml.stickToBottom && !atBottom(adj) && !user {
			// Moved away from the bottom by something other than the user
			// (focus scrolling, layout settling): put it back. The nested
			// value-changed this triggers runs the checks below.
			ml.Trace("value-changed: moved off bottom without user input, re-pinning")
			ml.scrollToEnd()
			return
		}
		wasStuck := ml.stickToBottom
		ml.stickToBottom = atBottom(adj)
		if wasStuck != ml.stickToBottom {
			ml.Trace("value-changed: pin %v -> %v (input=%s %dms ago, press=%v)", wasStuck, ml.stickToBottom,
				ml.lastInputKind, time.Since(ml.lastUserInput).Milliseconds(), ml.pressInside)
		} else if !ml.stickToBottom && !user {
			ml.Trace("value-changed: moved while unpinned, no user input")
		}
		if len(ml.MessageRows) > 0 && adj.Value() <= 50.0 && !ml.IsSearching && !ml.IsLoadingOlder && !ml.NoMoreOlder && ml.OnLoadOlder != nil {
			ml.Trace("load older: near top")
			ml.SetLoadingOlder(true)
			ml.OnLoadOlder()
		}
		ml.scheduleMediaVisibilityCheck()
	})

	// When the conversation does not fill the viewport there is nothing to
	// scroll, so value-changed never fires. Re-check whenever the viewport or
	// the content height changes (e.g. window resize, first allocation).
	//
	// The same signal re-pins the view to the bottom whenever the content or
	// the viewport changes size. It arrives after the viewport has placed the
	// list, so checkLayout places it again before the frame is drawn.
	ml.ScrolledWindow.VAdjustment().ConnectChanged(func() {
		ml.Trace("changed")
		if ml.stickToBottom {
			ml.scrollToEnd()
		}
		ml.MaybeLoadOlder()
		ml.scheduleMediaVisibilityCheck()
	})

	// Media bubbles release their textures on unmap (e.g. the chat view is
	// hidden or a detached window closes). Reload the visible ones once the
	// list is shown again. Bubbles don't reload on their own map signal,
	// because ListBox maps every row, including those far off-screen.
	ml.ListBox.ConnectMap(func() {
		ml.scheduleMediaVisibilityCheck()
	})

	// Watch user input on the scrolled window without consuming it, to know
	// when a scroll comes from the user. Typed controllers only: gotk4 wraps
	// the GdkEvent of EventControllerLegacy as a GObject, which it is not,
	// so that controller can't be used from Go.
	wheel := gtk.NewEventControllerScroll(gtk.EventControllerScrollVertical)
	wheel.SetPropagationPhase(gtk.PhaseCapture)
	wheel.ConnectScroll(func(dx, dy float64) bool {
		ml.noteUserInput("wheel")
		return false
	})
	ml.ScrolledWindow.AddController(wheel)

	// A press inside the list (scrollbar drag, touch panning). The gesture
	// ends early when a child such as the scrollbar claims the press, so
	// the press counts as held for as long as the button stays down (see
	// userScrolling).
	drag := gtk.NewGestureDrag()
	drag.SetPropagationPhase(gtk.PhaseCapture)
	drag.ConnectDragBegin(func(x, y float64) {
		ml.pressInside = true
		ml.noteUserInput("press")
	})
	drag.ConnectDragEnd(func(x, y float64) {
		ml.noteUserInput("press")
	})
	ml.ScrolledWindow.AddController(drag)

	keys := gtk.NewEventControllerKey()
	keys.SetPropagationPhase(gtk.PhaseCapture)
	keys.ConnectKeyPressed(func(keyval, keycode uint, state gdk.ModifierType) bool {
		ml.noteUserInput("key")
		return false
	})
	ml.ScrolledWindow.AddController(keys)

	// checkLayout runs after every layout of the window. The frame clock
	// belongs to the window, so (re)connect whenever the list is realized,
	// which also covers moving the chat into a detached window.
	var clock *gdk.FrameClock
	var layoutHandle coreglib.SignalHandle
	ml.ScrolledWindow.ConnectRealize(func() {
		fc := ml.ScrolledWindow.FrameClock()
		if fc == nil {
			return
		}
		clock = gdk.BaseFrameClock(fc)
		layoutHandle = clock.ConnectAfter("layout", ml.checkLayout)
	})
	ml.ScrolledWindow.ConnectUnrealize(func() {
		if clock != nil {
			clock.HandlerDisconnect(layoutHandle)
			clock = nil
		}
	})

	return ml
}

// checkLayout catches the list being drawn at a stale scroll position.
//
// GtkViewport holds back the adjustment's changed signal until it has
// already placed the list for the frame. When the content grows, the pin
// (see the changed handler) moves the value to the new bottom only then, and
// the viewport ignores the request to place the list again because it comes
// while the viewport is still being allocated. The adjustment then says
// "bottom" while the list stays where it was, cutting off the newest
// messages, until something else (typically the user scrolling) makes the
// viewport lay out again.
//
// This runs after GTK's layout and before the frame is drawn. When the list
// is not where the scroll value says, it asks the viewport to place it
// again, which GTK does within the same frame.
func (ml *MessageList) checkLayout() {
	viewport := ml.ListBox.Parent()
	if viewport == nil {
		return
	}
	alloc := ml.ListBox.Allocation()
	value := ml.ScrolledWindow.VAdjustment().Value()
	// The viewport places the list at -value, truncated to whole pixels.
	if math.Abs(float64(alloc.Y())+value) < 1 {
		ml.layoutRepairs = 0
		return
	}

	// At most one repair per frame, and give up after a few frames in a
	// row, so a mismatch that this can't fix never turns into an endless
	// layout loop.
	frame := int64(-1)
	if fc := ml.ScrolledWindow.FrameClock(); fc != nil {
		frame = gdk.BaseFrameClock(fc).FrameCounter()
	}
	if frame == ml.layoutRepairFrame {
		return
	}
	ml.layoutRepairFrame = frame
	if ml.layoutRepairs >= 3 {
		if ml.layoutRepairs == 3 {
			ml.Trace("layout: list still at y=%d, giving up", alloc.Y())
			ml.layoutRepairs++
		}
		return
	}
	ml.layoutRepairs++
	ml.Trace("layout: list at y=%d instead of %.0f, placing it again (repair %d)", alloc.Y(), -value, ml.layoutRepairs)
	gtk.BaseWidget(viewport).QueueAllocate()
}

// userInputWindow is how long after the last input event a scroll is still
// attributed to the user.
const userInputWindow = 300 * time.Millisecond

func (ml *MessageList) noteUserInput(kind string) {
	ml.lastUserInput = time.Now()
	ml.lastInputKind = kind
}

// userScrolling reports whether the current scroll is likely user-driven.
func (ml *MessageList) userScrolling() bool {
	if ml.pressInside {
		if ml.primaryButtonHeld() {
			return true
		}
		ml.pressInside = false
	}
	return time.Since(ml.lastUserInput) < userInputWindow
}

// primaryButtonHeld reports whether the primary pointer button is down.
func (ml *MessageList) primaryButtonHeld() bool {
	native := ml.ScrolledWindow.Native()
	if native == nil {
		return false
	}
	surface := native.Surface()
	display := gdk.DisplayGetDefault()
	if surface == nil || display == nil {
		return false
	}
	seat := display.DefaultSeat()
	if seat == nil {
		return false
	}
	pointer := gdk.BaseSeat(seat).Pointer()
	if pointer == nil {
		return false
	}
	_, _, mask, _ := gdk.BaseSurface(surface).DevicePosition(pointer)
	return mask&gdk.Button1Mask != 0
}

// resetUserInput forgets input and scroll momentum from the previous chat,
// so they don't carry over into the one being opened.
func (ml *MessageList) resetUserInput() {
	ml.pressInside = false
	ml.lastUserInput = time.Time{}
	ml.lastInputKind = ""
	// Turning kinetic scrolling off cancels a running deceleration, which
	// would otherwise keep moving the new chat for up to a second or so.
	if ml.ScrolledWindow.KineticScrolling() {
		ml.ScrolledWindow.SetKineticScrolling(false)
		ml.ScrolledWindow.SetKineticScrolling(true)
	}
}

func (ml *MessageList) SetLoadingOlder(loading bool) {
	ml.IsLoadingOlder = loading
	if loading {
		ml.LoadingSpinner.Show()
		ml.LoadingSpinner.Start()
	} else {
		ml.LoadingSpinner.Stop()
		ml.LoadingSpinner.Hide()
		// Chained loads: if the freshly rendered batch still does not fill
		// the viewport, keep pulling older messages.
		ml.MaybeLoadOlder()
	}
}

// MaybeLoadOlder requests older messages when the whole conversation fits in
// the viewport. In that case the scroll adjustment never moves, so the
// value-changed based trigger above never runs on its own.
func (ml *MessageList) MaybeLoadOlder() {
	if len(ml.MessageRows) == 0 || ml.IsSearching || ml.IsLoadingOlder || ml.NoMoreOlder || ml.OnLoadOlder == nil {
		return
	}

	adj := ml.ScrolledWindow.VAdjustment()
	pageSize := adj.PageSize()
	if pageSize <= 0 {
		// Not allocated yet; ConnectChanged will re-check once it is.
		return
	}
	if adj.Upper() > pageSize+1 {
		// The list is scrollable, the normal scroll trigger takes over.
		return
	}

	ml.Trace("load older: content fits the viewport")
	ml.SetLoadingOlder(true)
	ml.OnLoadOlder()
}

// scheduleFillCheck defers a viewport-fill check until GTK has laid out the
// rows that were just added. A plain timer is not enough: inserting a large
// batch can outlast it, and timers run ahead of the frame's layout, so the
// check would see the stale (often empty) adjustment and needlessly fetch
// older history. Tick callbacks run once per frame before layout, so the
// second tick comes after the layout of the frame that followed the insert.
func (ml *MessageList) scheduleFillCheck() {
	if ml.fillCheckScheduled {
		return
	}
	ml.fillCheckScheduled = true
	ticks := 0
	ml.ScrolledWindow.AddTickCallback(func(gtk.Widgetter, gdk.FrameClocker) bool {
		ticks++
		if ticks < 2 {
			return true
		}
		ml.fillCheckScheduled = false
		ml.MaybeLoadOlder()
		return false
	})
}

// scheduleMediaVisibilityCheck debounces a pass that releases decoded media
// textures for rows far outside the viewport and reloads those near it.
func (ml *MessageList) scheduleMediaVisibilityCheck() {
	if ml.mediaCheckScheduled {
		return
	}
	ml.mediaCheckScheduled = true
	glib.TimeoutAdd(120, func() bool {
		ml.mediaCheckScheduled = false
		ml.updateVisibleMedia()
		return false
	})
}

// updateVisibleMedia walks the rows in layout order and keeps only media
// textures within one extra screenful of the viewport. This bounds native
// texture memory for long chats without dropping every image at once.
func (ml *MessageList) updateVisibleMedia() {
	adj := ml.ScrolledWindow.VAdjustment()
	page := adj.PageSize()
	if page <= 0 {
		return
	}

	top := adj.Value()
	// Preload/release margin: one viewport above and below the visible area.
	lo := top - page
	hi := top + page + page

	var y float64
	var child gtk.Widgetter = ml.ListBox.FirstChild()
	for child != nil {
		row, ok := child.(*gtk.ListBoxRow)
		if !ok {
			break
		}

		h := float64(row.AllocatedHeight())
		if h > 0 {
			if id, exists := ml.RowToMessageID[row]; exists && id != "" {
				if bubble, exists := ml.MessageRows[id]; exists {
					if mb, isMedia := bubble.(bubbles.MediaBubble); isMedia {
						visible := y+h >= lo && y <= hi
						if visible {
							mb.ReloadTexture()
						} else {
							mb.ReleaseTexture()
						}
					}
				}
			}
		}
		y += h
		child = row.NextSibling()
	}
}

func (ml *MessageList) SetPinnedMessage(content string) {
	if content == "" {
		ml.PinnedMessageBar.Hide()
	} else {
		ml.PinnedMessageLabel.SetText(content)
		ml.PinnedMessageBar.Show()
	}
}

func (ml *MessageList) Clear() {
	ml.ClearKeyboardSelection()
	ml.ExitSelectionMode()

	// Reset the row maps before tearing down the rows so the adjustment
	// handlers don't mistake the emptying list for a chat that needs more
	// history loaded.
	ml.MessageRows = make(map[string]bubbles.Bubble)
	ml.MessageListRows = make(map[string]*gtk.ListBoxRow)
	ml.RowToMessageID = make(map[*gtk.ListBoxRow]string)
	ml.BubblesByJID = make(map[string][]bubbles.Bubble)
	ml.InsertIndex = -1
	ml.KeyboardSelectedID = ""
	ml.QuoteJumpStack = nil
	ml.PendingKeyboardSelectID = ""
	ml.stickToBottom = true
	ml.resetUserInput()

	for child := ml.ListBox.FirstChild(); child != nil; child = ml.ListBox.FirstChild() {
		ml.ListBox.Remove(child)
		// Break the closure ↔ widget cycles so the row can actually be freed.
		gtkutil.SeverTree(child)
	}

	ml.NoMoreOlder = false
	ml.SetLoadingOlder(false)

	// The removed rows (widgets, textures, pixbufs) are only freed once Go's
	// GC finalizes their gotk4 wrappers. The Go heap barely grows from GTK
	// objects, so make sure that happens now rather than minutes later.
	memreclaim.Reclaim()
}

// scrollDebug enables the [scroll] trace (WHATS_GTK_SCROLLDEBUG=1), used to
// diagnose chats that do not open at the newest message.
var scrollDebug = os.Getenv("WHATS_GTK_SCROLLDEBUG") == "1"

// Trace logs a scroll event together with the current adjustment state when
// WHATS_GTK_SCROLLDEBUG=1.
func (ml *MessageList) Trace(format string, args ...any) {
	if !scrollDebug {
		return
	}
	adj := ml.ScrolledWindow.VAdjustment()
	log.Printf("[scroll] %s %s | value=%.0f upper=%.0f page=%.0f bottom=%v pin=%v user=%v rows=%d loading=%v",
		time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...),
		adj.Value(), adj.Upper(), adj.PageSize(), atBottom(adj), ml.stickToBottom,
		ml.userScrolling(), len(ml.MessageRows), ml.IsLoadingOlder)
}

// bottomTolerance is how close (in px) to the end the view must be to count
// as "at the bottom".
const bottomTolerance = 8.0

func atBottom(adj *gtk.Adjustment) bool {
	return adj.Value() >= adj.Upper()-adj.PageSize()-bottomTolerance
}

func (ml *MessageList) scrollToEnd() {
	adj := ml.ScrolledWindow.VAdjustment()
	adj.SetValue(max(0, adj.Upper()-adj.PageSize()))
}

// ScrollToBottom pins the view to the newest message. It stays pinned while
// rows are laid out or media loads, until the view is scrolled away.
func (ml *MessageList) ScrollToBottom() {
	ml.Trace("ScrollToBottom")
	ml.stickToBottom = true
	ml.layoutRepairs = 0
	ml.scrollToEnd()
}

func (ml *MessageList) HighlightMessage(id string) {
	if row, ok := ml.MessageListRows[id]; ok {
		glib.IdleAdd(func() {
			row.AddCSSClass("highlighted-row")
			glib.TimeoutAdd(1500, func() bool {
				row.RemoveCSSClass("highlighted-row")
				return false
			})
		})
	}
}

func (ml *MessageList) ScrollToMessage(id string) {
	if row, ok := ml.MessageListRows[id]; ok {
		attempts := 0
		var tryScroll func() bool
		tryScroll = func() bool {
			attempts++
			_, destY, success := row.TranslateCoordinates(ml.ListBox, 0, 0)
			if success && destY >= 0 {
				adj := ml.ScrolledWindow.VAdjustment()
				ml.Trace("pin released: jump to message %s", id)
				ml.stickToBottom = false
				adj.SetValue(destY)
				ml.HighlightMessage(id)
				return false
			}
			if attempts >= 10 {
				return false
			}
			return true
		}
		glib.TimeoutAdd(50, tryScroll)
	} else if ml.OnLoadMessageRequest != nil {
		ml.OnLoadMessageRequest(id)
	}
}

func (ml *MessageList) AddSeparator(text string) {
	row := gtk.NewListBoxRow()
	row.SetFocusable(false)
	row.SetSelectable(false)
	row.AddCSSClass("message-row")
	row.AddCSSClass("message-row-connected")

	label := gtk.NewLabel(text)
	label.AddCSSClass("date-separator")
	row.SetChild(label)
	row.SetHAlign(gtk.AlignCenter)

	if ml.InsertIndex >= 0 {
		ml.ListBox.Insert(row, ml.InsertIndex)
		ml.InsertIndex++
	} else {
		ml.ListBox.Append(row)
	}

	ml.scheduleFillCheck()
}

func (ml *MessageList) EnterSelectionMode(initialMsgID string) {
	ml.IsSelectionMode = true
	ml.SelectedIDs = make(map[string]bool)
	if initialMsgID != "" {
		ml.SelectedIDs[initialMsgID] = true
	}

	for id, row := range ml.MessageListRows {
		if ml.SelectedIDs[id] {
			row.AddCSSClass("message-row-selected")
		} else {
			row.RemoveCSSClass("message-row-selected")
		}
	}

	count := len(ml.SelectedIDs)
	if count == 1 {
		ml.SelectionCountLabel.SetText("1 mensagem selecionada")
	} else {
		ml.SelectionCountLabel.SetText(fmt.Sprintf("%d mensagens selecionadas", count))
	}
	ml.SelectionBar.Show()
}

func (ml *MessageList) ToggleMessageSelection(id string) {
	if !ml.IsSelectionMode {
		return
	}
	if ml.SelectedIDs[id] {
		delete(ml.SelectedIDs, id)
		if row, ok := ml.MessageListRows[id]; ok {
			row.RemoveCSSClass("message-row-selected")
		}
	} else {
		ml.SelectedIDs[id] = true
		if row, ok := ml.MessageListRows[id]; ok {
			row.AddCSSClass("message-row-selected")
		}
	}

	count := len(ml.SelectedIDs)
	if count == 0 {
		ml.ExitSelectionMode()
		return
	}

	if count == 1 {
		ml.SelectionCountLabel.SetText("1 mensagem selecionada")
	} else {
		ml.SelectionCountLabel.SetText(fmt.Sprintf("%d mensagens selecionadas", count))
	}
}

func (ml *MessageList) ExitSelectionMode() {
	ml.IsSelectionMode = false
	ml.SelectedIDs = make(map[string]bool)
	if ml.SelectionBar != nil {
		ml.SelectionBar.Hide()
	}
	for _, row := range ml.MessageListRows {
		row.RemoveCSSClass("message-row-selected")
	}
}

// GetOrderedMessageIDs returns the message IDs in visual order (top to bottom).
func (ml *MessageList) GetOrderedMessageIDs() []string {
	type idIdx struct {
		id    string
		index int
	}
	var list []idIdx
	for id, row := range ml.MessageListRows {
		if row == nil {
			continue
		}
		idx := row.Index()
		if idx >= 0 {
			list = append(list, idIdx{id: id, index: idx})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].index < list[j].index
	})
	ids := make([]string, len(list))
	for i, item := range list {
		ids[i] = item.id
	}
	return ids
}

// HasKeyboardSelection reports whether a message is currently selected via keyboard.
func (ml *MessageList) HasKeyboardSelection() bool {
	return ml.KeyboardSelectedID != ""
}

// SelectMessageUp moves the keyboard selection up (older message) or selects the bottom-most message.
func (ml *MessageList) SelectMessageUp() bool {
	ids := ml.GetOrderedMessageIDs()
	if len(ids) == 0 {
		return false
	}

	if ml.KeyboardSelectedID == "" {
		ml.setKeyboardSelection(ids[len(ids)-1])
		return true
	}

	currIdx := -1
	for i, id := range ids {
		if id == ml.KeyboardSelectedID {
			currIdx = i
			break
		}
	}

	if currIdx > 0 {
		ml.setKeyboardSelection(ids[currIdx-1])
		return true
	} else if currIdx == 0 {
		// Keep top message selected
		return true
	}

	ml.setKeyboardSelection(ids[len(ids)-1])
	return true
}

// SelectMessageDown moves the keyboard selection down (newer message). If moving past the bottom, deselects.
func (ml *MessageList) SelectMessageDown() bool {
	if ml.KeyboardSelectedID == "" {
		return false
	}

	ids := ml.GetOrderedMessageIDs()
	if len(ids) == 0 {
		ml.ClearKeyboardSelection()
		return false
	}

	currIdx := -1
	for i, id := range ids {
		if id == ml.KeyboardSelectedID {
			currIdx = i
			break
		}
	}

	if currIdx >= 0 && currIdx < len(ids)-1 {
		ml.setKeyboardSelection(ids[currIdx+1])
		return true
	}

	// Reached after the newest message: clear selection
	ml.ClearKeyboardSelection()
	return true
}

// SelectMessageBlockUp jumps up to the previous block of messages from another person (skipping own messages and the current sender's block).
func (ml *MessageList) SelectMessageBlockUp() bool {
	if ml.KeyboardSelectedID == "" {
		return false
	}

	ids := ml.GetOrderedMessageIDs()
	if len(ids) == 0 {
		return false
	}

	currIdx := -1
	for i, id := range ids {
		if id == ml.KeyboardSelectedID {
			currIdx = i
			break
		}
	}
	if currIdx < 0 {
		return false
	}

	currBubble := ml.MessageRows[ids[currIdx]]
	if currBubble == nil {
		return false
	}

	currSender := currBubble.Sender()
	isCurrentOther := !currBubble.IsSelf()

	i := currIdx - 1
	if isCurrentOther {
		// Phase 1: Skip messages in the same contiguous sender block
		for i >= 0 {
			b, ok := ml.MessageRows[ids[i]]
			if !ok {
				i--
				continue
			}
			if b.IsSelf() {
				// Hit our own message: current other block has ended
				break
			}
			if b.Sender() != currSender {
				// Hit a different other sender: new block found!
				break
			}
			i--
		}
	}

	// Phase 2: Skip our own messages (isSelf) moving upwards until we hit another person's message
	for i >= 0 {
		b, ok := ml.MessageRows[ids[i]]
		if ok && !b.IsSelf() {
			ml.setKeyboardSelection(ids[i])
			return true
		}
		i--
	}

	// If at topmost other message, keep it selected
	return true
}

// SelectMessageBlockDown jumps down to the next block of messages from another person (skipping own messages and the current sender's block).
func (ml *MessageList) SelectMessageBlockDown() bool {
	if ml.KeyboardSelectedID == "" {
		return false
	}

	ids := ml.GetOrderedMessageIDs()
	if len(ids) == 0 {
		ml.ClearKeyboardSelection()
		return false
	}

	currIdx := -1
	for i, id := range ids {
		if id == ml.KeyboardSelectedID {
			currIdx = i
			break
		}
	}
	if currIdx < 0 {
		ml.ClearKeyboardSelection()
		return false
	}

	currBubble := ml.MessageRows[ids[currIdx]]
	if currBubble == nil {
		ml.ClearKeyboardSelection()
		return false
	}

	currSender := currBubble.Sender()
	isCurrentOther := !currBubble.IsSelf()

	i := currIdx + 1
	if isCurrentOther {
		// Phase 1: Skip messages in the same contiguous sender block downwards
		for i < len(ids) {
			b, ok := ml.MessageRows[ids[i]]
			if !ok {
				i++
				continue
			}
			if b.IsSelf() {
				// Hit our own message: current other block has ended
				break
			}
			if b.Sender() != currSender {
				// Hit a different other sender: new block reached!
				break
			}
			i++
		}
	}

	// Phase 2: Skip our own messages (isSelf) moving downwards until we hit another person's message
	for i < len(ids) {
		b, ok := ml.MessageRows[ids[i]]
		if ok && !b.IsSelf() {
			ml.setKeyboardSelection(ids[i])
			return true
		}
		i++
	}

	// Reached past the bottom-most other person's message: clear selection
	ml.ClearKeyboardSelection()
	return true
}

// ConfirmKeyboardReply initiates a reply to the currently keyboard-selected message.
func (ml *MessageList) ConfirmKeyboardReply() bool {
	if ml.KeyboardSelectedID == "" {
		return false
	}

	id := ml.KeyboardSelectedID
	bubble, ok := ml.MessageRows[id]
	if !ok {
		ml.ClearKeyboardSelection()
		return false
	}

	sender := bubble.Sender()
	if sender == "" {
		sender = "Unknown"
	}
	content := bubble.Content()

	ml.ClearKeyboardSelection()
	if ml.OnReplyRequest != nil {
		ml.OnReplyRequest(id, sender, content)
		return true
	}
	return false
}

// ClearKeyboardSelection clears any active keyboard selection highlight and resets the quote jump stack.
func (ml *MessageList) ClearKeyboardSelection() {
	if ml.KeyboardSelectedID != "" {
		if row, ok := ml.MessageListRows[ml.KeyboardSelectedID]; ok {
			row.RemoveCSSClass("message-row-reply-target")
		}
		ml.KeyboardSelectedID = ""
	}
	ml.QuoteJumpStack = nil
	ml.PendingKeyboardSelectID = ""
}

// SelectReferencedMessage jumps the keyboard selection to the message quoted/referenced by the currently selected message.
func (ml *MessageList) SelectReferencedMessage() bool {
	if ml.KeyboardSelectedID == "" {
		return false
	}

	bubble, ok := ml.MessageRows[ml.KeyboardSelectedID]
	if !ok || bubble == nil {
		return false
	}

	quotedID := bubble.QuotedID()
	if quotedID == "" {
		return false
	}

	currentID := ml.KeyboardSelectedID
	fmt.Printf("MessageList: Jumping to quoted message %s from %s\n", quotedID, currentID)

	if _, exists := ml.MessageListRows[quotedID]; exists {
		ml.QuoteJumpStack = append(ml.QuoteJumpStack, currentID)
		ml.setKeyboardSelection(quotedID)
		ml.ScrollToMessage(quotedID)
		return true
	}

	if ml.OnLoadMessageRequest != nil {
		ml.QuoteJumpStack = append(ml.QuoteJumpStack, currentID)
		ml.PendingKeyboardSelectID = quotedID
		ml.OnLoadMessageRequest(quotedID)
		return true
	}

	return false
}

// SelectReferencedMessageReturn jumps the keyboard selection back to the message that referenced the currently selected message.
func (ml *MessageList) SelectReferencedMessageReturn() bool {
	if len(ml.QuoteJumpStack) == 0 {
		return false
	}

	prevID := ml.QuoteJumpStack[len(ml.QuoteJumpStack)-1]
	ml.QuoteJumpStack = ml.QuoteJumpStack[:len(ml.QuoteJumpStack)-1]
	fmt.Printf("MessageList: Returning to original message %s\n", prevID)

	if _, exists := ml.MessageListRows[prevID]; exists {
		ml.setKeyboardSelection(prevID)
		ml.ScrollToMessage(prevID)
		return true
	}

	if ml.OnLoadMessageRequest != nil {
		ml.PendingKeyboardSelectID = prevID
		ml.OnLoadMessageRequest(prevID)
		return true
	}

	return false
}

func (ml *MessageList) setKeyboardSelection(id string) {
	if ml.KeyboardSelectedID != "" && ml.KeyboardSelectedID != id {
		if prevRow, ok := ml.MessageListRows[ml.KeyboardSelectedID]; ok {
			prevRow.RemoveCSSClass("message-row-reply-target")
		}
	}

	ml.KeyboardSelectedID = id
	if row, ok := ml.MessageListRows[id]; ok {
		row.AddCSSClass("message-row-reply-target")
		ml.scrollToKeyboardSelected(row)
	}
}

func (ml *MessageList) scrollToKeyboardSelected(row *gtk.ListBoxRow) {
	attempts := 0
	var tryScroll func() bool
	tryScroll = func() bool {
		attempts++
		_, destY, success := row.TranslateCoordinates(ml.ListBox, 0, 0)
		if success && destY >= 0 {
			adj := ml.ScrolledWindow.VAdjustment()
			val := adj.Value()
			pageSize := adj.PageSize()
			h := float64(row.Height())
			if h <= 0 {
				h = 40
			}

			if destY < val {
				ml.Trace("pin released: keyboard selection")
				ml.stickToBottom = false
				adj.SetValue(destY - 20)
			} else if destY+h > val+pageSize {
				ml.Trace("pin released: keyboard selection")
				ml.stickToBottom = false
				adj.SetValue(destY + h - pageSize + 20)
			}
			return false
		}
		if attempts >= 5 {
			return false
		}
		return true
	}
	glib.TimeoutAdd(20, tryScroll)
}

func (ml *MessageList) showContextMenu(id string, b bubbles.Bubble) {
	popover := gtk.NewPopover()
	popover.ConnectClosed(func() {
		if ml.OnContextMenuClosed != nil {
			ml.OnContextMenuClosed()
		}
		glib.IdleAdd(func() {
			popover.Unparent()
		})
	})
	box := gtk.NewBox(gtk.OrientationVertical, 0)

	// 1. Reply button
	replyBtn := gtk.NewButtonWithLabel("Responder")
	replyBtn.SetHasFrame(false)
	replyBtn.ConnectClicked(func() {
		popover.Popdown()
		if ml.OnReplyRequest != nil {
			ml.OnReplyRequest(id, b.Sender(), b.Content())
		}
	})
	box.Append(replyBtn)

	// 2. Copy text button (if message has non-empty text and is not sticker)
	if text := b.Content(); text != "" && !strings.HasPrefix(text, "[Sticker") {
		copyBtn := gtk.NewButtonWithLabel("Copiar Texto")
		copyBtn.SetHasFrame(false)
		copyBtn.ConnectClicked(func() {
			gdk.DisplayGetDefault().Clipboard().SetText(text)
			popover.Popdown()
		})
		box.Append(copyBtn)
	}

	// 3. Edit text button (only for user's own sent text messages)
	if b.IsSelf() && b.MediaPath() == "" && b.Content() != "" && !strings.HasPrefix(b.Content(), "[Sticker") && !strings.HasPrefix(b.Content(), "🚫 Esta mensagem foi apagada") {
		editBtn := gtk.NewButtonWithLabel("Editar")
		editBtn.SetHasFrame(false)
		editBtn.ConnectClicked(func() {
			popover.Popdown()
			if ml.OnEditRequest != nil {
				ml.OnEditRequest(id, b.Content())
			}
		})
		box.Append(editBtn)
	}

	fwdBtn := gtk.NewButtonWithLabel("Encaminhar")
	fwdBtn.SetHasFrame(false)
	fwdBtn.ConnectClicked(func() {
		popover.Popdown()
		if ml.OnForwardMessagesRequest != nil {
			ml.OnForwardMessagesRequest([]string{id})
		}
	})
	box.Append(fwdBtn)

	selBtn := gtk.NewButtonWithLabel("Selecionar")
	selBtn.SetHasFrame(false)
	selBtn.ConnectClicked(func() {
		popover.Popdown()
		ml.EnterSelectionMode(id)
	})
	box.Append(selBtn)

	box.Append(gtk.NewSeparator(gtk.OrientationHorizontal))

	pinBtn := gtk.NewButtonWithLabel("Pin Message")
	pinBtn.SetHasFrame(false)
	pinBtn.ConnectClicked(func() {
		popover.Popdown()
		durationPopover := gtk.NewPopover()
		dBox := gtk.NewBox(gtk.OrientationVertical, 0)
		durations := []struct {
			Label string
			Secs  uint32
		}{
			{"24 Hours", 86400},
			{"7 Days", 604800},
			{"30 Days", 2592000},
		}
		for _, d := range durations {
			btn := gtk.NewButtonWithLabel(d.Label)
			btn.SetHasFrame(false)
			dSecs := d.Secs
			btn.ConnectClicked(func() {
				if ml.OnPinMessage != nil {
					ml.OnPinMessage(id, true, dSecs)
				}
				durationPopover.Popdown()
			})
			dBox.Append(btn)
		}
		durationPopover.SetChild(dBox)
		gtkutil.PopupTransient(durationPopover, b.Widget().(gtk.Widgetter))
	})
	box.Append(pinBtn)

	unpinBtn := gtk.NewButtonWithLabel("Unpin Message")
	unpinBtn.SetHasFrame(false)
	unpinBtn.ConnectClicked(func() {
		if ml.OnPinMessage != nil {
			ml.OnPinMessage(id, false, 0)
		}
		popover.Popdown()
	})
	box.Append(unpinBtn)

	if mPath := b.MediaPath(); mPath != "" {
		if absPath, err := filepath.Abs(mPath); err == nil {
			mPath = absPath
		}
		box.Append(gtk.NewSeparator(gtk.OrientationHorizontal))

		openBtn := gtk.NewButtonWithLabel("Abrir")
		openBtn.SetHasFrame(false)
		openBtn.ConnectClicked(func() {
			exec.Command("xdg-open", mPath).Start()
			popover.Popdown()
		})
		box.Append(openBtn)

		folderBtn := gtk.NewButtonWithLabel("Mostrar na Pasta")
		folderBtn.SetHasFrame(false)
		folderBtn.ConnectClicked(func() {
			uri := "file://" + mPath
			cmd := exec.Command("dbus-send", "--session", "--dest=org.freedesktop.FileManager1",
				"--type=method_call", "/org/freedesktop/FileManager1",
				"org.freedesktop.FileManager1.ShowItems",
				"array:string:"+uri, "string:")
			if err := cmd.Run(); err != nil {
				exec.Command("xdg-open", filepath.Dir(mPath)).Start()
			}
			popover.Popdown()
		})
		box.Append(folderBtn)

		saveAsBtn := gtk.NewButtonWithLabel("Salvar Como...")
		saveAsBtn.SetHasFrame(false)
		saveAsBtn.ConnectClicked(func() {
			popover.Popdown()
			dialog := gtk.NewFileDialog()
			dialog.SetInitialName(filepath.Base(mPath))
			var win *gtk.Window
			if root := gtk.BaseWidget(b.Widget()).Root(); root != nil {
				if w, ok := root.Cast().(*gtk.Window); ok {
					win = w
				}
			}
			dialog.Save(context.Background(), win, func(res gio.AsyncResulter) {
				file, err := dialog.SaveFinish(res)
				if err == nil && file != nil {
					destPath := file.Path()
					data, err := os.ReadFile(mPath)
					if err == nil {
						_ = os.WriteFile(destPath, data, 0644)
					}
				}
			})
		})
		box.Append(saveAsBtn)

		copyPathBtn := gtk.NewButtonWithLabel("Copiar Caminho")
		copyPathBtn.SetHasFrame(false)
		copyPathBtn.ConnectClicked(func() {
			gdk.DisplayGetDefault().Clipboard().SetText(mPath)
			popover.Popdown()
		})
		box.Append(copyPathBtn)
	}

	if _, isSticker := b.(*bubbles.StickerBubble); isSticker {
		box.Append(gtk.NewSeparator(gtk.OrientationHorizontal))

		isFav := false
		if ml.IsStickerFavorite != nil {
			isFav = ml.IsStickerFavorite(id, b.MediaPath())
		}
		favLabel := "⭐ Favoritar Figurinha"
		if isFav {
			favLabel = "Remover dos Favoritos"
		}
		favBtn := gtk.NewButtonWithLabel(favLabel)
		favBtn.SetHasFrame(false)
		favBtn.ConnectClicked(func() {
			popover.Popdown()
			if ml.OnToggleFavoriteSticker != nil {
				ml.OnToggleFavoriteSticker(id, b.MediaPath(), !isFav)
			}
		})
		box.Append(favBtn)

		sendAgainBtn := gtk.NewButtonWithLabel("Enviar Figurinha")
		sendAgainBtn.SetHasFrame(false)
		sendAgainBtn.ConnectClicked(func() {
			popover.Popdown()
			if ml.OnSendStickerFile != nil && b.MediaPath() != "" {
				ml.OnSendStickerFile(b.MediaPath())
			}
		})
		box.Append(sendAgainBtn)
	}

	// Delete message options
	box.Append(gtk.NewSeparator(gtk.OrientationHorizontal))
	delBtn := gtk.NewButtonWithLabel("Apagar...")
	delBtn.SetHasFrame(false)
	delBtn.AddCSSClass("destructive-action")
	delBtn.ConnectClicked(func() {
		popover.Popdown()
		delPopover := gtk.NewPopover()
		dBox := gtk.NewBox(gtk.OrientationVertical, 0)

		if b.IsSelf() {
			delAllBtn := gtk.NewButtonWithLabel("Apagar para todos")
			delAllBtn.SetHasFrame(false)
			delAllBtn.AddCSSClass("destructive-action")
			delAllBtn.ConnectClicked(func() {
				delPopover.Popdown()
				if ml.OnRevokeMessage != nil {
					ml.OnRevokeMessage(id)
				}
			})
			dBox.Append(delAllBtn)
		}

		delMeBtn := gtk.NewButtonWithLabel("Apagar para mim")
		delMeBtn.SetHasFrame(false)
		delMeBtn.ConnectClicked(func() {
			delPopover.Popdown()
			if ml.OnDeleteLocalMessage != nil {
				ml.OnDeleteLocalMessage(id)
			}
		})
		dBox.Append(delMeBtn)

		delPopover.SetChild(dBox)
		gtkutil.PopupTransient(delPopover, b.Widget().(gtk.Widgetter))
	})
	box.Append(delBtn)

	popover.SetChild(box)
	gtkutil.PopupTransient(popover, b.Widget().(gtk.Widgetter))
}

func (ml *MessageList) RemoveMessage(id string) {
	if row, exists := ml.MessageListRows[id]; exists && row != nil {
		ml.ListBox.Remove(row)
		gtkutil.SeverTree(row)
		delete(ml.MessageListRows, id)
		delete(ml.RowToMessageID, row)
		delete(ml.MessageRows, id)
		delete(ml.SelectedIDs, id)
	}
}

func (ml *MessageList) addBubble(id string, b bubbles.Bubble, isCont bool) {
	row := gtk.NewListBoxRow()
	memdiag.TrackObject("message_row", row)
	row.SetFocusable(false)
	row.AddCSSClass("message-row")
	if isCont {
		row.AddCSSClass("message-row-connected")
	}

	row.SetChild(b.Widget())

	click := gtk.NewGestureClick()
	click.SetButton(3)
	click.ConnectPressed(func(n int, x, y float64) {
		ml.showContextMenu(id, b)
	})
	row.AddController(click)

	leftClick := gtk.NewGestureClick()
	leftClick.SetButton(1)
	leftClick.SetPropagationPhase(gtk.PhaseCapture)
	leftClick.ConnectPressed(func(n int, x, y float64) {
		if ml.IsSelectionMode {
			if id != "" {
				ml.ToggleMessageSelection(id)
			}
			return
		}
		if ml.IsSearching && id != "" {
			if ml.OnSearchResultClick != nil {
				ml.OnSearchResultClick(id)
			}
		}
	})
	row.AddController(leftClick)

	if id != "" {
		ml.MessageListRows[id] = row
		ml.RowToMessageID[row] = id
	}

	if ml.InsertIndex >= 0 {
		ml.ListBox.Insert(row, ml.InsertIndex)
		ml.InsertIndex++
	} else {
		ml.ListBox.Append(row)
	}

	if ml.PendingKeyboardSelectID != "" && id == ml.PendingKeyboardSelectID {
		targetID := ml.PendingKeyboardSelectID
		ml.PendingKeyboardSelectID = ""
		glib.TimeoutAdd(100, func() bool {
			ml.setKeyboardSelection(targetID)
			ml.HighlightMessage(targetID)
			return false
		})
	}

	ml.scheduleFillCheck()
	ml.scheduleMediaVisibilityCheck()
}

func (ml *MessageList) registerBubble(id, jid string, bubble bubbles.Bubble, isCont bool) {
	if id != "" {
		ml.MessageRows[id] = bubble
	}
	if jid != "" {
		ml.BubblesByJID[jid] = append(ml.BubblesByJID[jid], bubble)
	}

	bubble.SetOnQuotedClick(func(qid string) {
		ml.ScrollToMessage(qid)
	})
	bubble.SetOnReplyRequest(func() {
		sender := bubble.Sender()
		if sender == "" {
			sender = "Unknown"
		}
		if ml.OnReplyRequest != nil {
			ml.OnReplyRequest(id, sender, bubble.Content())
		}
	})
	bubble.SetOnReactionRequest(func(emoji string) {
		if ml.OnSendReaction != nil {
			ml.OnSendReaction(id, emoji)
		}
	})
	bubble.SetOnMentionClick(func(mjid string) {
		if ml.OnMentionClick != nil {
			ml.OnMentionClick(mjid)
		}
	})
	bubble.SetOnBubbleClick(func() {
		if ml.IsSearching && id != "" {
			if ml.OnSearchResultClick != nil {
				ml.OnSearchResultClick(id)
			}
		}
	})

	ml.addBubble(id, bubble, isCont)
}

func (ml *MessageList) AddMessage(id, jid, name, text string, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string) {
	bubble, err := bubbles.NewTextBubble(name, text, isSelf, status, tStr, av)
	if err == nil {
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) AddImage(id, jid, name, text string, tex, thumb *gdk.Texture, path string, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string, w, h int) {
	bubble, err := bubbles.NewImageBubble(name, text, tex, thumb, isSelf, status, tStr, av, w, h)
	if err == nil {
		bubble.SetFilePath(path)
		bubble.OnDownloadRequest = func() {
			if ml.OnDownloadMedia != nil {
				ml.OnDownloadMedia(id)
			}
		}
		bubble.OnOpenRequest = func(path string) {
			if ml.OnOpenImage != nil {
				ml.OnOpenImage(path)
			}
		}
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) AddSticker(id, jid, name, path string, tex, thumb *gdk.Texture, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string, w, h int) {
	bubble, err := bubbles.NewStickerBubble(name, tex, thumb, isSelf, status, tStr, av, w, h, path)
	if err == nil {
		bubble.OnDownloadRequest = func() {
			if ml.OnDownloadMedia != nil {
				ml.OnDownloadMedia(id)
			}
		}
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) AddAudio(id, jid, name string, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string) {
	bubble, err := bubbles.NewAudioBubble(name, isSelf, status, tStr, av)
	if err == nil {
		bubble.OnDownloadRequest = func() {
			if ml.OnDownloadMedia != nil {
				ml.OnDownloadMedia(id)
			}
		}
		bubble.OnPlayRequest = func() {
			go func() {
				err := ml.AudioPlayer.Play(bubble.AudioPath(), func() {
					glib.IdleAdd(func() {
						bubble.SetPlaying(false)
						bubble.SetProgress(0)
					})
				}, func(current, total time.Duration) {
					if total > 0 {
						progress := float64(current) / float64(total) * 100
						glib.IdleAdd(func() {
							bubble.SetProgress(progress)
						})
					}
				})
				if err != nil {
					fmt.Printf("MessageList: Audio play error: %v\n", err)
					glib.IdleAdd(func() {
						bubble.SetPlaying(false)
					})
					return
				}
				glib.IdleAdd(func() {
					bubble.SetPlaying(true)
				})
			}()
		}
		bubble.OnStopRequest = func() {
			ml.AudioPlayer.Stop()
		}
		bubble.OnSeekRequest = func(percent float64) {
			ml.AudioPlayer.Seek(percent)
		}
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) AddVideo(id, jid, name, text string, thumb *gdk.Texture, path string, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string, w, h int) {
	bubble, err := bubbles.NewVideoBubble(name, text, thumb, path, isSelf, status, tStr, av, w, h)
	if err == nil {
		bubble.OnDownloadRequest = func() {
			if ml.OnDownloadMedia != nil {
				ml.OnDownloadMedia(id)
			}
		}
		bubble.OnOpenRequest = func(path string) {
			if ml.OnOpenImage != nil {
				ml.OnOpenImage(path)
			}
		}
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) AddDocument(id, jid, name, fileName string, thumb *gdk.Texture, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string) {
	bubble, err := bubbles.NewDocumentBubble(name, fileName, thumb, isSelf, status, tStr, av)
	if err == nil {
		bubble.OnDownloadRequest = func() {
			if ml.OnDownloadMedia != nil {
				ml.OnDownloadMedia(id)
			}
		}
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) AddPoll(id, jid, name, question string, options []string, votes map[string][]string, myJID string, isSelf, isCont bool, status, tStr string, av *gdk.Texture, qID, qSender, qContent string) {
	bubble, err := bubbles.NewPollBubble(id, name, question, options, isSelf, status, tStr, av)
	if err == nil {
		if votes != nil {
			bubble.UpdateVotes(votes, myJID)
		}
		bubble.SetOnVote(func(selected []string) {
			if ml.OnSendPollVote != nil {
				ml.OnSendPollVote(id, jid, isSelf, selected)
			}
		})
		bubble.SetQuotedMessage(qID, qSender, qContent)
		ml.registerBubble(id, jid, bubble, isCont)
	}
}

func (ml *MessageList) UpdatePollVotes(msgID string, votes map[string][]string, myJID string) {
	if bubble, ok := ml.MessageRows[msgID]; ok {
		if pb, isPoll := bubble.(*bubbles.PollBubble); isPoll {
			pb.UpdateVotes(votes, myJID)
		}
	}
}

func (ml *MessageList) UpdateMessageStatus(id, status string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() { bubble.SetStatus(status) })
	}
}

func (ml *MessageList) UpdateMessageProgress(id string, fraction float64) {
	if bubble, exists := ml.MessageRows[id]; exists {
		bubble.SetProgress(fraction)
	}
}

func (ml *MessageList) UpdateMessageContent(id, content string, isEdited bool) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() {
			bubble.SetContentText(content)
			bubble.SetEdited(isEdited)
		})
	}
}

func (ml *MessageList) UpdateMessageReactions(id string, reactions []string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() { bubble.SetReactions(reactions) })
	}
}

func (ml *MessageList) UpdateMessagePinned(id string, pinned bool) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() { bubble.SetPinned(pinned) })
	}
}

func (ml *MessageList) UpdateMessageForwarded(id string, forwarded bool) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() { bubble.SetForwarded(forwarded) })
	}
}

func (ml *MessageList) UpdateMessageSticker(id, path string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		if sb, ok := bubble.(*bubbles.StickerBubble); ok {
			sb.UpdateStickerImage(nil, path)
			// The download may have finished for a sticker far off-screen;
			// let the visibility pass release it again if so.
			ml.scheduleMediaVisibilityCheck()
		}
	}
}

func (ml *MessageList) UpdateMessageImage(id string, tex *gdk.Texture, path string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() {
			bubble.UpdateImage(tex, path)
			// A download may complete for a message that is scrolled far
			// off-screen; release its texture right away instead of holding
			// it until the next scroll event.
			ml.scheduleMediaVisibilityCheck()
		})
	}
}

func (ml *MessageList) UpdateMessageVideo(id string, path string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		glib.IdleAdd(func() { bubble.UpdateVideo(path) })
	}
}

func (ml *MessageList) UpdateMessageAudio(id string, path string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		if ab, ok := bubble.(*bubbles.AudioBubble); ok {
			ab.SetAudioPath(path)
		}
	}
}

func (ml *MessageList) UpdateMessageDocument(id string, path string) {
	if bubble, exists := ml.MessageRows[id]; exists {
		if db, ok := bubble.(*bubbles.DocumentBubble); ok {
			db.UpdateDocument(path)
		}
	}
}
