package ui

import (
	"fmt"
	"os"
	"whats-gtk/internal/database"
	"whats-gtk/internal/events"
	"whats-gtk/internal/logger"
	"whats-gtk/internal/media"
	"whats-gtk/internal/memdiag"
	"whats-gtk/internal/paths"
	"whats-gtk/internal/ui/call"
	"whats-gtk/internal/ui/chat"
	"whats-gtk/internal/ui/info"
	"whats-gtk/internal/ui/logview"
	"whats-gtk/internal/ui/sidebar"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gdkpixbuf/v2"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

type App struct {
	Window                  *adw.ApplicationWindow
	Sidebar                 *sidebar.Sidebar
	ChatView                *chat.ChatView
	InfoView                *info.InfoView
	InfoFlap                *adw.Flap
	QRDialog                *gtk.Window
	QRImage                 *gtk.Image
	ZoomLevel               float64
	ZoomCSSProvider         *gtk.CSSProvider
	OnKeyPressed            func(key string, mods gdk.ModifierType) bool
	OnUserActivity          func()
	OnModifiersChanged      func(mods gdk.ModifierType)
	OnSearchRequested       func()
	OnNewChatRequested      func()
	OnNextChatRequested     func()
	OnPreviousChatRequested func()
	OnCtrlReleased          func()
	OnCancelCycle           func() bool
	OnCommitCycle           func() bool
	DetachedChats           map[string]*chat.ChatView
	DetachedWindows         map[string]*adw.Window
	ActiveMainJID           string
	EventBus                *events.EventBus
	ResolveJIDFunc          func(jid string) string
	OnClose                 func()
	LogWindow               *logview.LogWindow
	CallWindow              *call.CallWindow
}

func NewApp(app *adw.Application, bus *events.EventBus) (*App, error) {
	window := adw.NewApplicationWindow(&app.Application)
	window.SetTitle("WhatsApp GTK")
	window.SetDefaultSize(1000, 700)
	window.SetHideOnClose(false)

	loadCSS()

	splitView := adw.NewOverlaySplitView()

	s, err := sidebar.NewSidebar()
	if err != nil {
		return nil, err
	}

	cv, err := chat.NewChatView()
	if err != nil {
		return nil, err
	}

	iv := info.NewInfoView()

	infoFlap := adw.NewFlap()
	infoFlap.SetContent(cv.Box)
	infoFlap.SetFlap(iv.Box)
	infoFlap.SetFlapPosition(gtk.PackEnd)
	infoFlap.SetFoldPolicy(adw.FlapFoldPolicyAlways)
	infoFlap.SetTransitionType(adw.FlapTransitionTypeOver)
	infoFlap.SetModal(true)
	infoFlap.SetSwipeToOpen(false)
	infoFlap.SetSwipeToClose(true)
	infoFlap.SetRevealFlap(false)

	var a *App

	cv.OnHeaderClick = func() {
		if a != nil && a.ActiveMainJID == "" {
			return
		}
		infoFlap.SetRevealFlap(!infoFlap.RevealFlap())
	}

	iv.OnClose = func() {
		infoFlap.SetRevealFlap(false)
	}

	splitView.SetSidebar(s.Box)
	splitView.SetContent(infoFlap)
	window.SetContent(splitView)

	a = &App{
		Window:          window,
		Sidebar:         s,
		ChatView:        cv,
		InfoView:        iv,
		InfoFlap:        infoFlap,
		ZoomLevel:       1.0,
		ZoomCSSProvider: gtk.NewCSSProvider(),
		DetachedChats:   make(map[string]*chat.ChatView),
		DetachedWindows: make(map[string]*adw.Window),
		EventBus:        bus,
	}

	a.setupSubscriptions()
	a.WatchActivity(window)

	window.Connect("close-request", func() bool {
		if a.OnClose != nil {
			a.OnClose()
			return true
		}
		return false
	})

	gtk.StyleContextAddProviderForDisplay(gdk.DisplayGetDefault(), a.ZoomCSSProvider, gtk.STYLE_PROVIDER_PRIORITY_APPLICATION)

	keyCtrl := gtk.NewEventControllerKey()
	keyCtrl.ConnectKeyPressed(func(keyval uint, keycode uint, state gdk.ModifierType) bool {
		keyName := gdk.KeyvalName(keyval)

		if state&gdk.ControlMask != 0 && state&gdk.ShiftMask != 0 {
			if keyName == "f" || keyName == "F" {
				if a.OnSearchRequested != nil {
					a.OnSearchRequested()
					return true
				}
			}
			if keyName == "l" || keyName == "L" {
				a.ShowLogWindow()
				return true
			}
		} else if keyName == "F12" {
			a.ShowLogWindow()
			return true
		} else if state&gdk.ControlMask != 0 {
			switch keyName {
			case "q", "Q":
				if a.OnClose != nil {
					a.OnClose()
					return true
				}
			case "n", "N":
				if a.OnNewChatRequested != nil {
					a.OnNewChatRequested()
					return true
				}
			case "plus", "equal", "KP_Add":
				a.Zoom(0.1)
				return true
			case "minus", "underscore", "KP_Subtract":
				a.Zoom(-0.1)
				return true
			case "space":
				a.Sidebar.SearchEntry.GrabFocus()
				return true
			}
		}

		if keyName == "Control_L" || keyName == "Control_R" {
			if a.OnModifiersChanged != nil {
				a.OnModifiersChanged(state | gdk.ControlMask)
			}
		}
		if a.OnKeyPressed != nil {
			return a.OnKeyPressed(keyName, state)
		}
		return false
	})
	keyCtrl.ConnectKeyReleased(func(keyval uint, keycode uint, state gdk.ModifierType) {
		keyName := gdk.KeyvalName(keyval)
		if keyName == "Control_L" || keyName == "Control_R" {
			if a.OnModifiersChanged != nil {
				// When released, we explicitly clear the control mask bit for the callback
				a.OnModifiersChanged(state &^ gdk.ControlMask)
			}
			if a.OnCtrlReleased != nil {
				a.OnCtrlReleased()
			}
		}
	})
	captureKeyCtrl := gtk.NewEventControllerKey()
	captureKeyCtrl.SetPropagationPhase(gtk.PhaseCapture)
	captureKeyCtrl.ConnectKeyPressed(func(keyval uint, keycode uint, state gdk.ModifierType) bool {
		keyName := gdk.KeyvalName(keyval)
		isCtrl := state&gdk.ControlMask != 0
		isShift := state&gdk.ShiftMask != 0 || keyval == gdk.KEY_ISO_Left_Tab || keyName == "ISO_Left_Tab"
		isTab := keyval == gdk.KEY_Tab || keyval == gdk.KEY_ISO_Left_Tab || keyval == gdk.KEY_KP_Tab || keyName == "Tab" || keyName == "ISO_Left_Tab" || keyName == "KP_Tab"
		if isCtrl && isTab {
			if isShift {
				if a.OnPreviousChatRequested != nil {
					a.OnPreviousChatRequested()
					return true
				}
			} else {
				if a.OnNextChatRequested != nil {
					a.OnNextChatRequested()
					return true
				}
			}
			return true
		}
		if isCtrl && (keyval == gdk.KEY_Return || keyval == gdk.KEY_KP_Enter || keyName == "Return" || keyName == "KP_Enter") {
			if a.OnCommitCycle != nil && a.OnCommitCycle() {
				return true
			}
		}
		if keyval == gdk.KEY_Escape || keyName == "Escape" {
			if a.OnCancelCycle != nil && a.OnCancelCycle() {
				return true
			}
			if a.InfoFlap != nil && a.InfoFlap.RevealFlap() {
				a.InfoFlap.SetRevealFlap(false)
				return true
			}
		}
		return false
	})
	captureKeyCtrl.ConnectKeyReleased(func(keyval uint, keycode uint, state gdk.ModifierType) {
		keyName := gdk.KeyvalName(keyval)
		if keyval == gdk.KEY_Control_L || keyval == gdk.KEY_Control_R || keyName == "Control_L" || keyName == "Control_R" {
			if a.OnCtrlReleased != nil {
				a.OnCtrlReleased()
			}
		}
	})
	window.AddController(captureKeyCtrl)

	window.AddController(keyCtrl)

	return a, nil
}

// eventControllerAdder is implemented by GTK widgets and windows that can host
// event controllers.
type eventControllerAdder interface {
	AddController(gtk.EventControllerer)
}

// WatchActivity installs input event controllers on w so that pointer motion,
// clicks, scrolling and key presses are reported through OnUserActivity. It is
// used by the standby watcher to detect whether the user is still interacting
// with a chat window.
func (a *App) WatchActivity(w eventControllerAdder) {
	motion := gtk.NewEventControllerMotion()
	motion.ConnectMotion(func(x, y float64) {
		a.notifyUserActivity()
	})
	motion.ConnectEnter(func(x, y float64) {
		a.notifyUserActivity()
	})
	w.AddController(motion)

	click := gtk.NewGestureClick()
	click.ConnectPressed(func(nPress int, x, y float64) {
		a.notifyUserActivity()
	})
	w.AddController(click)

	scroll := gtk.NewEventControllerScroll(gtk.EventControllerScrollBothAxes)
	scroll.ConnectScroll(func(dx, dy float64) bool {
		a.notifyUserActivity()
		return false
	})
	scroll.ConnectScrollBegin(func() {
		a.notifyUserActivity()
	})
	w.AddController(scroll)

	key := gtk.NewEventControllerKey()
	key.SetPropagationPhase(gtk.PhaseCapture)
	key.ConnectKeyPressed(func(keyval, keycode uint, state gdk.ModifierType) bool {
		a.notifyUserActivity()
		return false
	})
	w.AddController(key)
}

// notifyUserActivity forwards a detected input event to the activity callback.
func (a *App) notifyUserActivity() {
	if a.OnUserActivity != nil {
		a.OnUserActivity()
	}
}

func (a *App) setupSubscriptions() {
	ch := a.EventBus.Subscribe(events.EventChatMessagesLoaded)
	go func() {
		for ev := range ch {
			if payload, ok := ev.Data.(events.ChatMessagesPayload); ok {
				// Preload pixbufs in background goroutine so GTK main loop stays responsive
				preloadedPixbufs := make(map[string]*gdkpixbuf.Pixbuf)
				preloadedStickerPixbufs := make(map[string]*gdkpixbuf.Pixbuf)

				for _, m := range payload.Messages {
					if (m.Type == "image" || m.Type == "video") && m.DocumentPath != "" {
						if pb, _ := gdkpixbuf.NewPixbufFromFileAtSize(m.DocumentPath, media.MaxDisplaySize, media.MaxDisplaySize); pb != nil {
							preloadedPixbufs[m.ID] = pb
						}
					} else if m.Type == "sticker" {
						_, pb := preloadStickerData(m)
						if pb != nil {
							preloadedStickerPixbufs[m.ID] = pb
						}
					}
				}

				glib.IdleAdd(func() {
					cv := a.GetChatViewForJID(payload.JID)
					if cv == nil {
						return
					}

					cv.MessageList.Trace("messages loaded: jid=%s append=%v count=%d", payload.JID, payload.Append, len(payload.Messages))
					if !payload.Append {
						cv.Clear()
					} else {
						if len(payload.Messages) == 0 {
							cv.MessageList.NoMoreOlder = true
							cv.SetLoadingOlder(false)
							return
						}
					}

					var oldUpper float64
					var lastPrependedDate string
					if payload.Append {
						oldUpper = cv.MessageList.ScrolledWindow.VAdjustment().Upper()
						cv.MessageList.InsertIndex = 0
					}

					for _, m := range payload.Messages {
						if m.DateSeparator != "" {
							cv.AddSeparator(m.DateSeparator)
							if payload.Append {
								lastPrependedDate = m.DateSeparator
							}
						}

						if m.Type == "text" {
							cv.AddMessage(m.ID, m.JID, m.SenderName, m.Content, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
						} else if m.Type == "image" || m.Type == "video" || m.Type == "sticker" {
							var texImg, texThumb *gdk.Texture
							texThumb = bytesToTexture(m.Thumbnail)

							if pb, ok := preloadedPixbufs[m.ID]; ok && pb != nil {
								texImg = gdk.NewTextureForPixbuf(pb)
							} else if m.DocumentPath != "" && m.Type != "sticker" {
								if pixbuf, _ := gdkpixbuf.NewPixbufFromFileAtSize(m.DocumentPath, media.MaxDisplaySize, media.MaxDisplaySize); pixbuf != nil {
									texImg = gdk.NewTextureForPixbuf(pixbuf)
								}
							}

							memdiag.TrackObject("texture.thumb", texThumb)
							memdiag.TrackObject("texture.image", texImg)
							if m.Type == "image" {
								cv.AddImage(m.ID, m.JID, m.SenderName, m.Content, texImg, texThumb, m.DocumentPath, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText, m.MediaWidth, m.MediaHeight)
							} else if m.Type == "sticker" {
								var stkrTex *gdk.Texture
								if pb, ok := preloadedStickerPixbufs[m.ID]; ok && pb != nil {
									stkrTex = gdk.NewTextureForPixbuf(pb)
								}
								if stkrTex == nil {
									_, stkrTex = loadSticker(m)
								}
								memdiag.TrackObject("texture.sticker", stkrTex)
								cv.AddSticker(m.ID, m.JID, m.SenderName, stickerPath(m), stkrTex, texThumb, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText, m.MediaWidth, m.MediaHeight)
							} else if m.Type == "video" {
								cv.AddVideo(m.ID, m.JID, m.SenderName, m.Content, texThumb, m.DocumentPath, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText, m.MediaWidth, m.MediaHeight)
							}
						} else if m.Type == "audio" {
							cv.AddAudio(m.ID, m.JID, m.SenderName, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
							if m.AudioPath != "" {
								cv.UpdateMessageAudio(m.ID, m.AudioPath)
							}
						} else if m.Type == "document" {
							texThumb := bytesToTexture(m.Thumbnail)
							cv.AddDocument(m.ID, m.JID, m.SenderName, m.Content, texThumb, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
							if m.DocumentPath != "" {
								cv.UpdateMessageDocument(m.ID, m.DocumentPath)
							}
						} else if m.Type == "poll" {
							cv.AddPoll(m.ID, m.JID, m.SenderName, m.Content, m.PollOptions, m.PollVotes, m.MyJID, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
						}

						if len(m.Reactions) > 0 {
							cv.UpdateMessageReactions(m.ID, m.Reactions)
						}
						if m.IsPinned {
							cv.UpdateMessagePinned(m.ID, true)
						}
						if m.IsViewOnce {
							if b, exists := cv.MessageList.MessageRows[m.ID]; exists {
								b.SetViewOnce(true)
							}
						}
						if m.IsForwarded {
							cv.UpdateMessageForwarded(m.ID, true)
						}
						if m.IsEdited {
							if b, exists := cv.MessageList.MessageRows[m.ID]; exists {
								b.SetEdited(true)
							}
						}
					}

					if payload.Append {
						if lastPrependedDate != "" {
							if oldRow := cv.MessageList.ListBox.RowAtIndex(cv.MessageList.InsertIndex); oldRow != nil {
								if child := oldRow.Child(); child != nil {
									if label, ok := child.(*gtk.Label); ok {
										if label.HasCSSClass("date-separator") && label.Text() == lastPrependedDate {
											cv.MessageList.ListBox.Remove(oldRow)
										}
									}
								}
							}
						}

						cv.MessageList.InsertIndex = -1
						if len(payload.Messages) < 50 {
							cv.MessageList.NoMoreOlder = true
						}

						attempts := 0
						var tryAdjust func() bool
						tryAdjust = func() bool {
							attempts++
							adj := cv.MessageList.ScrolledWindow.VAdjustment()
							newUpper := adj.Upper()
							diff := newUpper - oldUpper
							if diff > 0 {
								cv.MessageList.Trace("prepend: keeping position, +%.0f", diff)
								adj.SetValue(adj.Value() + diff)
								cv.SetLoadingOlder(false)
								return false
							}
							// Nothing to scroll: the content still fits in the
							// viewport, so there is no offset to preserve. Let
							// the message list decide whether another batch of
							// older messages is needed.
							if adj.Upper() <= adj.PageSize()+1 {
								cv.SetLoadingOlder(false)
								return false
							}
							if attempts >= 20 {
								cv.SetLoadingOlder(false)
								return false
							}
							return true
						}
						glib.TimeoutAdd(30, tryAdjust)
					} else {
						cv.ScrollToBottom()
					}
				})
			}
		}
	}()

	chLive := a.EventBus.Subscribe(events.EventLiveMessageReceived)
	go func() {
		for ev := range chLive {
			if payload, ok := ev.Data.(events.LiveUIMessagePayload); ok {
				glib.IdleAdd(func() {
					preview := database.FormatMessagePreview(payload.Message.Content, "", payload.Message.Type)
					if a.Sidebar != nil {
						a.Sidebar.SetChatLastMessage(payload.JID, preview)
					}

					cv := a.GetChatViewForJID(payload.JID)
					if cv == nil {
						return
					}

					m := payload.Message
					if m.DateSeparator != "" {
						cv.AddSeparator(m.DateSeparator)
					}

					if m.Type == "text" {
						cv.AddMessage(m.ID, m.JID, m.SenderName, m.Content, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
					} else if m.Type == "image" || m.Type == "video" || m.Type == "sticker" {
						var texImg, texThumb *gdk.Texture
						texThumb = bytesToTexture(m.Thumbnail)

						if m.DocumentPath != "" && m.Type != "sticker" {
							pixbuf, _ := gdkpixbuf.NewPixbufFromFileAtSize(m.DocumentPath, media.MaxDisplaySize, media.MaxDisplaySize)
							if pixbuf != nil {
								texImg = gdk.NewTextureForPixbuf(pixbuf)
							}
						}

						memdiag.TrackObject("texture.thumb", texThumb)
						memdiag.TrackObject("texture.image", texImg)
						if m.Type == "image" {
							cv.AddImage(m.ID, m.JID, m.SenderName, m.Content, texImg, texThumb, m.DocumentPath, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText, m.MediaWidth, m.MediaHeight)
						} else if m.Type == "sticker" {
							_, stkrTex := loadSticker(m)
							memdiag.TrackObject("texture.sticker", stkrTex)
							cv.AddSticker(m.ID, m.JID, m.SenderName, stickerPath(m), stkrTex, texThumb, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText, m.MediaWidth, m.MediaHeight)
						} else if m.Type == "video" {
							cv.AddVideo(m.ID, m.JID, m.SenderName, m.Content, texThumb, m.DocumentPath, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText, m.MediaWidth, m.MediaHeight)
						}
					} else if m.Type == "audio" {
						cv.AddAudio(m.ID, m.JID, m.SenderName, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
						if m.AudioPath != "" {
							cv.UpdateMessageAudio(m.ID, m.AudioPath)
						}
					} else if m.Type == "document" {
						texThumb := bytesToTexture(m.Thumbnail)
						cv.AddDocument(m.ID, m.JID, m.SenderName, m.Content, texThumb, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
						if m.DocumentPath != "" {
							cv.UpdateMessageDocument(m.ID, m.DocumentPath)
						}
					} else if m.Type == "poll" {
						cv.AddPoll(m.ID, m.JID, m.SenderName, m.Content, m.PollOptions, m.PollVotes, m.MyJID, m.IsFromMe, m.IsContinuation, m.Status, m.TimeString, m.Avatar, m.QuotedMsgID, m.QuotedMsgSender, m.QuotedMsgText)
					}

					if len(m.Reactions) > 0 {
						cv.UpdateMessageReactions(m.ID, m.Reactions)
					}
					if m.IsPinned {
						cv.UpdateMessagePinned(m.ID, true)
					}
					if m.IsViewOnce {
						if b, exists := cv.MessageList.MessageRows[m.ID]; exists {
							b.SetViewOnce(true)
						}
					}
					if m.IsForwarded {
						cv.UpdateMessageForwarded(m.ID, true)
					}
					if m.IsEdited {
						if b, exists := cv.MessageList.MessageRows[m.ID]; exists {
							b.SetEdited(true)
						}
					}

					// Own messages (e.g. sent from the phone) always jump to the
					// end. Others are followed only if the view was already at
					// the bottom, which the message list handles on its own.
					if m.IsFromMe {
						cv.ScrollToBottom()
					}
				})
			}
		}
	}()

	chSidebar := a.EventBus.Subscribe(events.EventChatUpdated)
	go func() {
		for ev := range chSidebar {
			if jid, ok := ev.Data.(string); ok {
				glib.IdleAdd(func() {
					a.Sidebar.MoveChatToTop(jid)
				})
			}
		}
	}()

	chContacts := a.EventBus.Subscribe(events.EventContactsUpdated)
	go func() {
		for ev := range chContacts {
			if items, ok := ev.Data.([]events.SidebarItem); ok {
				glib.IdleAdd(func() {
					a.Sidebar.SetRefreshing(true)
					a.Sidebar.SyncChats(items)
					foundActive := false
					for _, item := range items {
						if item.JID == a.ActiveMainJID {
							foundActive = true
							break
						}
					}
					if foundActive && a.ActiveMainJID != "" {
						a.Sidebar.SelectChat(a.ActiveMainJID)
					}
					a.Sidebar.SetRefreshing(false)
				})
			}
		}
	}()
}

func bytesToTexture(data []byte) *gdk.Texture {
	if len(data) == 0 {
		return nil
	}
	loader := gdkpixbuf.NewPixbufLoader()
	loader.Write(data)
	loader.Close()
	pix := loader.Pixbuf()
	if pix == nil {
		return nil
	}
	return gdk.NewTextureForPixbuf(pix)
}

func loadCSS() {
	cssProvider := gtk.NewCSSProvider()
	cssProvider.LoadFromData(`
		#chat-view-box { background-color: #efe7de; }
		#message-list { background-color: #efe7de; }
		.message-row { background-color: transparent; padding: 8px 12px; }
		.message-row-connected { padding-top: 1px; padding-bottom: 1px; }
		.message-bubble {
			padding: 6px 10px;
			border-radius: 8px;
			margin: 2px 0;
			color: #000000;
		}
		.bubble-self { background-color: #dcf8c6; }
		.bubble-other { background-color: #ffffff; }
		.softread-popover {
			padding: 0;
		}
		.softread-header {
			padding: 6px 10px;
		}
		.softread-badge {
			font-size: 7.5pt;
			padding: 2px 8px;
			border-radius: 9999px;
			background-color: alpha(@accent_color, 0.15);
			color: @accent_color;
			font-weight: bold;
		}
		.softread-bubble-self {
			background-color: alpha(#25d366, 0.28);
			color: @window_fg_color;
			border-radius: 10px;
			padding: 6px 10px;
			margin: 2px 0;
			max-width: 260px;
		}
		.softread-bubble-other {
			background-color: alpha(@window_fg_color, 0.08);
			color: @window_fg_color;
			border-radius: 10px;
			padding: 6px 10px;
			margin: 2px 0;
			max-width: 260px;
		}
		.chat-header-name { font-weight: bold; font-size: 11pt; cursor: pointer; }
		.info-view-box {
			background-color: @window_bg_color;
			border-left: 1px solid @borders;
			box-shadow: -4px 0 16px rgba(0, 0, 0, 0.2);
		}
		.message-time { color: #667781; font-size: 7pt; margin-left: 2px; }
		.status-overlay { margin-top: -10px; margin-right: -4px; margin-bottom: -2px; }
		.message-sender-name { color: #008069; font-weight: bold; font-size: 9pt; margin-bottom: 2px; }
		.message-image { border-radius: 4px; }
		.document-bubble-main {
			background-color: rgba(0,0,0,0.03);
			border-radius: 4px;
			overflow: hidden;
		}
		.document-preview-image {
			min-height: 120px;
			max-height: 120px;
			min-width: 240px;
			object-fit: cover;
		}
		.document-info-box {
			background-color: rgba(0,0,0,0.05);
		}
		.sticker-placeholder {
			background-color: rgba(0,0,0,0.05);
			border-radius: 8px;
			border: 1px dashed rgba(0,0,0,0.1);
		}
		.image-container {
			border-radius: 8px;
			overflow: hidden;
		}
		.image-placeholder {
			background-color: rgba(0, 0, 0, 0.12);
			border-radius: 8px;
		}
		.image-download-button {
			background-color: rgba(0, 0, 0, 0.55);
			color: #ffffff;
			border-radius: 50%;
			min-width: 48px;
			min-height: 48px;
			box-shadow: 0 2px 6px rgba(0, 0, 0, 0.3);
		}
		.image-download-button:hover {
			background-color: rgba(0, 0, 0, 0.75);
		}
		.video-container {
			border-radius: 8px;
			overflow: hidden;
		}
		.video-placeholder {
			background: linear-gradient(135deg, rgba(30, 41, 59, 0.8) 0%, rgba(15, 23, 42, 0.9) 100%);
			color: #94a3b8;
			border-radius: 8px;
		}
		.video-action-button {
			background-color: rgba(11, 20, 26, 0.65);
			color: #ffffff;
			border-radius: 50%;
			min-width: 52px;
			min-height: 52px;
			box-shadow: 0 4px 12px rgba(0, 0, 0, 0.4);
			transition: all 180ms ease;
		}
		.video-action-button:hover {
			background-color: rgba(11, 20, 26, 0.85);
		}
		.video-loading-bar {
			min-height: 4px;
			margin: 0;
			border-radius: 0 0 8px 8px;
		}
		progressbar.video-loading-bar trough {
			min-height: 4px;
			background-color: rgba(0, 0, 0, 0.5);
			border-radius: 0 0 8px 8px;
			border: none;
		}
		progressbar.video-loading-bar progress {
			background-color: #00a884;
			min-height: 4px;
			border-radius: 0 0 8px 8px;
		}
		.message-sticker { margin: 4px; }
		.sticker-picker-popover {
			padding: 4px;
		}
		.sticker-picker-tile {
			padding: 4px;
			margin: 2px;
			border-radius: 8px;
			transition: all 150ms ease;
		}
		.sticker-picker-tile:hover {
			background-color: rgba(0, 0, 0, 0.08);
		}
		.sticker-grid {
			padding: 4px;
		}
		.reactions-container {
			margin-top: 2px;
			margin-bottom: 2px;
		}
		.reaction-badge {
			background-color: #ffffff;
			border: 1px solid #d1d7db;
			border-radius: 12px;
			padding: 2px 6px;
			font-size: 10pt;
			box-shadow: 0 1px 1px rgba(0,0,0,0.1);
		}
		.quoted-message {
			background-color: rgba(0,0,0,0.05);
			border-left: 4px solid #34b7f1;
			padding: 4px 8px;
			border-radius: 4px;
			margin-bottom: 4px;
		}
		.quoted-sender {
			color: #34b7f1;
			font-weight: bold;
			font-size: 9pt;
		}
		.reply-preview {
			background-color: #f0f2f5;
			border-top: 1px solid #d1d7db;
			padding: 8px 16px;
		}
		.audio-play-button {
			background: transparent;
			border: none;
			color: #667781;
			padding: 0;
			margin: 0;
		}
		.audio-play-button:hover {
			color: #111b21;
		}
		.message-reactions-btn {
			background: transparent;
			border: none;
			color: #8696a0;
			padding: 0;
			margin: 0 4px;
		}
		.message-reactions-btn:hover {
			color: #111b21;
		}
		scale.audio-slider contents trough highlight {
			background-color: #00a884;
		}
		scale.audio-slider contents trough {
			background-color: #d1d7db;
			min-height: 4px;
		}
		scale.audio-slider contents trough slider {
			background-color: #00a884;
			min-width: 12px;
			min-height: 12px;
			margin: -4px;
		}
		.pinned-message-bar {
			background-color: #ffffff;
			border-bottom: 1px solid #d1d7db;
			padding: 8px 16px;
			box-shadow: 0 1px 2px rgba(0,0,0,0.05);
		}
		.pin-icon {
			color: #8696a0;
			margin-right: 4px;
		}
		.receipt-read {
			color: #53bdeb;
		}
		.receipt-failed {
			color: #e01b24;
			font-weight: bold;
		}
		.date-separator {
			background-color: #ffffff;
			border-radius: 8px;
			padding: 4px 12px;
			margin: 8px 0;
			font-size: 9pt;
			color: #54656f;
			box-shadow: 0 1px 1px rgba(0,0,0,0.05);
		}
		.media-progress {
			margin-top: 4px;
			min-height: 4px;
		}
		progressbar.media-progress trough {
			min-height: 4px;
			border-radius: 2px;
		}
		progressbar.media-progress progress {
			background-color: #00a884;
			border-radius: 2px;
		}
		.forwarded-indicator {
			color: #667781;
			margin-bottom: 2px;
		}
		.forwarded-label {
			font-size: 8.5pt;
			font-style: italic;
			color: #667781;
		}
		.highlighted-row {
			background-color: rgba(0, 168, 132, 0.18);
			border-radius: 4px;
			transition: background-color 0.8s ease-out;
		}
		.highlighted-row .message-bubble {
			background-color: #d9fdd3;
			box-shadow: 0 0 0 2px #00a884, 0 2px 8px rgba(0, 168, 132, 0.4);
			transition: background-color 0.8s ease-out, box-shadow 0.8s ease-out;
		}
		.selection-bar {
			background-color: #f0f2f5;
			border-bottom: 1px solid #d1d7db;
			padding: 8px 16px;
			box-shadow: 0 1px 3px rgba(0,0,0,0.1);
		}
		.message-row-selected {
			background-color: rgba(0, 168, 132, 0.22);
			border-radius: 6px;
		}
		.message-row-selected .message-bubble {
			box-shadow: 0 0 0 2px #00a884;
		}
		.message-row-reply-target {
			background-color: rgba(53, 132, 228, 0.20);
			border-radius: 8px;
			transition: background-color 150ms ease;
		}
		.message-row-reply-target .message-bubble {
			box-shadow: 0 0 0 2px #3584e4;
		}
		.error-label {
			color: #e01b24;
			font-size: 9pt;
		}
		.chat-drop-active {
			outline: 2px dashed #3584e4;
			outline-offset: -4px;
			background-color: rgba(53, 132, 228, 0.08);
		}
		.description-editor-scroll {
			border: 1px solid @borders;
			border-radius: 8px;
			background-color: @view_bg_color;
		}
		.description-editor-scroll:focus-within {
			border-color: @accent_color;
		}
		.description-editor-view {
			background-color: transparent;
			color: @view_fg_color;
		}
		.call-btn-circle {
			min-width: 52px;
			min-height: 52px;
			padding: 12px;
		}
		.call-avatar {
			margin-bottom: 8px;
		}
		.call-video-box {
			background-color: #0b141a;
			border-radius: 12px;
			overflow: hidden;
			min-width: 340px;
			min-height: 260px;
			border: 1px solid rgba(255, 255, 255, 0.08);
		}
	`)
	gtk.StyleContextAddProviderForDisplay(gdk.DisplayGetDefault(), cssProvider, gtk.STYLE_PROVIDER_PRIORITY_APPLICATION)
}

func (a *App) Show() { a.Window.Present() }

func (a *App) ShowQRCode(tex *gdk.Texture) {
	if a.QRDialog == nil {
		a.QRDialog = gtk.NewWindow()
		a.QRDialog.SetTitle("Scan QR Code")
		a.QRDialog.SetTransientFor(&a.Window.Window)
		a.QRDialog.SetModal(true)
		a.QRDialog.SetResizable(false)

		box := gtk.NewBox(gtk.OrientationVertical, 10)
		box.SetMarginBottom(20)
		box.SetMarginTop(20)
		box.SetMarginStart(20)
		box.SetMarginEnd(20)

		label := gtk.NewLabel("Scan this QR code with WhatsApp on your phone")
		box.Append(label)

		a.QRImage = gtk.NewImage()
		a.QRImage.SetPixelSize(256)
		a.QRImage.SetFromPaintable(tex)
		box.Append(a.QRImage)

		a.QRDialog.SetChild(box)
	} else {
		a.QRImage.SetFromPaintable(tex)
	}
	a.QRDialog.Present()
}

func (a *App) HideQRCode() {
	if a.QRDialog != nil {
		a.QRDialog.Destroy()
		a.QRDialog = nil
		a.QRImage = nil
	}
}

func (a *App) Zoom(delta float64) {
	a.ZoomLevel += delta
	if a.ZoomLevel < 0.5 {
		a.ZoomLevel = 0.5
	} else if a.ZoomLevel > 3.0 {
		a.ZoomLevel = 3.0
	}
	a.applyZoom()
}

func (a *App) ResetZoom() {
	a.ZoomLevel = 1.0
	a.applyZoom()
}

func (a *App) applyZoom() {
	css := "window { font-size: " + fmt.Sprintf("%.1f", a.ZoomLevel*10) + "pt; }"
	a.ZoomCSSProvider.LoadFromData(css)
}

func (a *App) IsSameJID(j1, j2 string) bool {
	if j1 == j2 {
		return true
	}
	if j1 == "" || j2 == "" {
		return false
	}
	if a.ResolveJIDFunc != nil {
		r1 := a.ResolveJIDFunc(j1)
		r2 := a.ResolveJIDFunc(j2)
		if r1 != "" && r1 == r2 {
			return true
		}
	}
	return false
}

func (a *App) GetChatViewForJID(jid string) *chat.ChatView {
	if jid == "" {
		return nil
	}
	if cv, ok := a.DetachedChats[jid]; ok {
		return cv
	}
	if a.ActiveMainJID == jid {
		return a.ChatView
	}
	for dJID, cv := range a.DetachedChats {
		if a.IsSameJID(dJID, jid) {
			return cv
		}
	}
	if a.IsSameJID(a.ActiveMainJID, jid) {
		return a.ChatView
	}
	return nil
}

func loadSticker(m events.UIMessage) (*gdkpixbuf.PixbufAnimation, *gdk.Texture) {
	stkrPath := m.DocumentPath
	if stkrPath == "" && m.Content != "" {
		if _, err := os.Stat(m.Content); err == nil {
			stkrPath = m.Content
		}
	}
	if stkrPath == "" {
		conv := paths.MediaPath(m.ID + ".webp")
		if _, err := os.Stat(conv); err == nil {
			stkrPath = conv
		}
	}

	if stkrPath == "" {
		return nil, nil
	}

	// Never load animation here - only static preview
	// Animation will be loaded on-demand in the bubble when visible
	pixbuf, _ := gdkpixbuf.NewPixbufFromFileAtSize(stkrPath, 160, 160)
	if pixbuf != nil {
		return nil, gdk.NewTextureForPixbuf(pixbuf)
	}
	return nil, nil
}

// stickerPath resolves the on-disk location of a sticker's media file so the
// bubble can lazily (re)load its animation at display size.
func stickerPath(m events.UIMessage) string {
	if m.DocumentPath != "" {
		return m.DocumentPath
	}
	if m.Content != "" {
		if _, err := os.Stat(m.Content); err == nil {
			return m.Content
		}
	}
	conv := paths.MediaPath(m.ID + ".webp")
	if _, err := os.Stat(conv); err == nil {
		return conv
	}
	return ""
}

func preloadStickerData(m events.UIMessage) (*gdkpixbuf.PixbufAnimation, *gdkpixbuf.Pixbuf) {
	stkrPath := m.DocumentPath
	if stkrPath == "" && m.Content != "" {
		if _, err := os.Stat(m.Content); err == nil {
			stkrPath = m.Content
		}
	}
	if stkrPath == "" {
		conv := paths.MediaPath(m.ID + ".webp")
		if _, err := os.Stat(conv); err == nil {
			stkrPath = conv
		}
	}
	if stkrPath == "" {
		return nil, nil
	}
	// Only static preview for preloading
	pixbuf, _ := gdkpixbuf.NewPixbufFromFileAtSize(stkrPath, 160, 160)
	return nil, pixbuf
}

// ShowLogWindow presents the live system log viewer window.
func (a *App) ShowLogWindow() {
	if a.LogWindow == nil || a.LogWindow.Window == nil {
		a.LogWindow = logview.NewLogWindow(&a.Window.Window, logger.GetBuffer())
		a.LogWindow.Window.ConnectDestroy(func() {
			a.LogWindow = nil
		})
	}
	a.LogWindow.Show()
}

// ShowCallWindow presents the VoIP call window.
func (a *App) ShowCallWindow() *call.CallWindow {
	if a.CallWindow == nil || a.CallWindow.Window == nil {
		a.CallWindow = call.NewCallWindow(&a.Window.Window)
		a.CallWindow.Window.ConnectDestroy(func() {
			a.CallWindow = nil
		})
	}
	a.CallWindow.Show()
	return a.CallWindow
}

// CloseCallWindow closes and cleans up the VoIP call window.
func (a *App) CloseCallWindow() {
	if a.CallWindow != nil {
		a.CallWindow.Close()
		a.CallWindow = nil
	}
}
