package bridge

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"whats-gtk/internal/backend"
	"whats-gtk/internal/database"
	"whats-gtk/internal/events"
	"whats-gtk/internal/media"
	"whats-gtk/internal/memdiag"
	"whats-gtk/internal/memreclaim"
	"whats-gtk/internal/ui"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	meowEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"whats-gtk/internal/ui/chat"
)

// ChatController handles user-initiated actions: chat selection, message sending,
// reactions, pins, and window events. It delegates search, media, and group sync to helper files.
type ChatController struct {
	Backend  *backend.Backend
	App      *ui.App
	DB       *database.AppDB
	Messages *MessageService
	Contacts *ContactService
	Media    *MediaService
	Mapper   *ViewMapper
	EventBus *events.EventBus
	ctx      context.Context

	OldestMessageTimes map[string]time.Time

	selectedJID          *types.JID
	lastSender           string
	lastDateStr          string
	activeProfileID      int64
	sidebarMutex         sync.Mutex
	searchSerial         int
	lastGroupSync        map[string]time.Time
	cachedGroupInfo      map[string]*types.GroupInfo
	groupMutex           sync.RWMutex
	typingMu             sync.Mutex
	typingStates         map[string]*typingState
	incomingPresence     map[string]string
	incomingTypingTimers map[string]*time.Timer

	standbyMu      sync.Mutex
	standbyEnabled bool
	standbyActive  bool
	windowActive   bool
	standbyTimeout time.Duration
	lastActivity   time.Time
	pendingReads   []pendingRead
}

// NewChatController creates a new ChatController.
func NewChatController(b *backend.Backend, app *ui.App, db *database.AppDB, msgs *MessageService, contacts *ContactService, media *MediaService, ctx context.Context, bus *events.EventBus, mapper *ViewMapper) *ChatController {
	activeProfileID, _ := db.GetActiveProfileID()
	cc := &ChatController{
		Backend:              b,
		App:                  app,
		DB:                   db,
		Messages:             msgs,
		Contacts:             contacts,
		Media:                media,
		Mapper:               mapper,
		EventBus:             bus,
		ctx:                  ctx,
		activeProfileID:      activeProfileID,
		lastGroupSync:        make(map[string]time.Time),
		cachedGroupInfo:      make(map[string]*types.GroupInfo),
		OldestMessageTimes:   make(map[string]time.Time),
		typingStates:         make(map[string]*typingState),
		incomingPresence:     make(map[string]string),
		incomingTypingTimers: make(map[string]*time.Timer),
		standbyEnabled:       true,
		standbyTimeout:       DefaultStandbyTimeout,
		lastActivity:         time.Now(),
	}
	cc.LoadStandbySettings()
	cc.setupSubscriptions()
	return cc
}

func (cc *ChatController) setupSubscriptions() {
	events.SubscribeTypedCtx(cc.ctx, cc.EventBus, events.EventMessageReceived, func(payload events.LiveMessagePayload) {
		if msg, ok := payload.Msg.(*meowEvents.Message); ok {
			cc.HandleLiveMessage(msg, payload.IsSyncing)
		}
	})
}

// GetChatJIDs returns all alias JIDs for a given chat (clean JID, resolved canonical JID, contact JID, contact LID).
func (cc *ChatController) GetChatJIDs(jidStr string) []string {
	if jidStr == "" {
		return nil
	}
	jidsMap := map[string]bool{jidStr: true}
	if parsed, err := types.ParseJID(jidStr); err == nil {
		clean := parsed.ToNonAD().String()
		jidsMap[clean] = true
		if cc.Messages != nil {
			resolved := cc.Messages.ResolveJID(parsed).ToNonAD().String()
			if resolved != "" {
				jidsMap[resolved] = true
			}
		}
	}
	if contact, err := cc.DB.GetContact(jidStr); err == nil && contact != nil {
		if contact.JID != "" {
			jidsMap[contact.JID] = true
		}
		if contact.LID.Valid && contact.LID.String != "" {
			jidsMap[contact.LID.String] = true
		}
	}
	if strings.HasSuffix(jidStr, "@lid") {
		if c, err := cc.DB.GetContactByLID(jidStr); err == nil && c != nil {
			if c.JID != "" {
				jidsMap[c.JID] = true
			}
		}
	}
	var res []string
	for j := range jidsMap {
		if j != "" {
			res = append(res, j)
		}
	}
	return res
}

func (cc *ChatController) HandleLiveMessage(msg *meowEvents.Message, isSyncing bool) {
	resolvedChat := cc.Messages.ResolveJID(msg.Info.Chat)
	selectedJID := cc.selectedJID
	jidStr := resolvedChat.ToNonAD().String()
	rawChatJID := msg.Info.Chat.ToNonAD().String()

	isCurrentChat := false
	if selectedJID != nil {
		selClean := selectedJID.ToNonAD().String()
		isCurrentChat = (jidStr == selClean || rawChatJID == selClean || (cc.App != nil && (cc.App.IsSameJID(selClean, jidStr) || cc.App.IsSameJID(selClean, rawChatJID))))
	}

	if !isSyncing || isCurrentChat {
		if isCurrentChat {
			if cc.App.Window.IsActive() {
				cc.MarkRead(msg.Info.Chat, []string{msg.Info.ID}, msg.Info.Sender, time.Now())
			}
		} else if cc.App != nil && cc.App.DetachedWindows != nil {
			isDetachedActive := false
			if dWin, ok := cc.App.DetachedWindows[jidStr]; ok && dWin != nil && dWin.IsActive() {
				isDetachedActive = true
			} else if dWin, ok := cc.App.DetachedWindows[rawChatJID]; ok && dWin != nil && dWin.IsActive() {
				isDetachedActive = true
			}
			if isDetachedActive {
				cc.MarkRead(msg.Info.Chat, []string{msg.Info.ID}, msg.Info.Sender, time.Now())
			}
		}

		cc.EventBus.Publish(events.Event{
			Type: events.EventChatUpdated,
			Data: jidStr,
		})

		dbMsg, err := cc.DB.GetMessage(msg.Info.ID)
		if err == nil {
			tStr := msg.Info.Timestamp.Format("15:04")
			sName := ""
			var av *gdk.Texture
			isCont := false

			resolvedSender := cc.Messages.ResolveJID(msg.Info.Sender)
			sJID := resolvedSender.ToNonAD().String()
			isCont = sJID == cc.lastSender

			if msg.Info.Chat.Server == types.GroupServer && !msg.Info.IsFromMe {
				if !isCont {
					sName = cc.Contacts.ResolveSenderName(sJID)
					av = cc.Contacts.GetAvatar(sJID)
				}
			}
			cc.lastSender = sJID

			uiMsg := cc.Mapper.MapMessage(*dbMsg, sName, tStr, av, isCont)
			dateStr := cc.Mapper.FormatMessageDate(msg.Info.Timestamp)
			if dateStr != cc.lastDateStr {
				uiMsg.DateSeparator = dateStr
				cc.lastDateStr = dateStr
			}

			cc.EventBus.Publish(events.Event{
				Type: events.EventLiveMessageReceived,
				Data: events.LiveUIMessagePayload{
					JID:       jidStr,
					Message:   uiMsg,
					IsSyncing: isSyncing,
				},
			})
		}
	}
}

func (cc *ChatController) SelectedJID() *types.JID { return cc.selectedJID }
func (cc *ChatController) LastSender() string      { return cc.lastSender }

func (cc *ChatController) HandleWindowActive() {
	cc.HandleUserActivity()
	if cc.App.Window.IsActive() {
		jid := cc.SelectedJID()
		if jid != nil && cc.Backend != nil && cc.Backend.Client != nil {
			cc.MarkRead(*jid, []string{}, types.JID{}, time.Now())
		}
	}
}

func (cc *ChatController) SetLastSender(s string)  { cc.lastSender = s }
func (cc *ChatController) LastDateStr() string     { return cc.lastDateStr }
func (cc *ChatController) SetLastDateStr(s string) { cc.lastDateStr = s }

func (cc *ChatController) HandleChatSelected(jidStr string) {
	cc.HandleUserActivity()

	jid, err := types.ParseJID(jidStr)
	if err != nil {
		return
	}
	jid = cc.Messages.ResolveJID(jid)
	cleanJID := jid.ToNonAD().String()

	if cc.App != nil && cc.App.DetachedWindows != nil {
		if win, ok := cc.App.DetachedWindows[cleanJID]; ok && win != nil {
			win.Present()
			return
		}
		for dJID, win := range cc.App.DetachedWindows {
			if cc.App.IsSameJID(dJID, cleanJID) && win != nil {
				win.Present()
				return
			}
		}
	}

	if cc.selectedJID != nil && cc.selectedJID.ToNonAD().String() == jid.ToNonAD().String() {
		glib.IdleAdd(func() {
			if cc.App.ChatView != nil {
				cc.App.ChatView.FocusEntry()
			}
		})
		return
	}

	prevJID := ""
	if cc.selectedJID != nil {
		cc.StopTyping(*cc.selectedJID)
		prevJID = cc.selectedJID.ToNonAD().String()
	}
	memdiag.Event("switch " + prevJID + " -> " + cleanJID)

	cc.selectedJID = &jid
	cc.lastSender = ""
	cc.App.ActiveMainJID = jid.ToNonAD().String()

	if contact, err := cc.DB.GetContact(jid.String()); err == nil {
		headerName := contact.DisplayName()
		if jid.Server == types.GroupServer {
			if cc.DB.IsCommunity(jid.String()) {
				headerName = "[C] " + headerName
			} else {
				headerName = "[G] " + headerName
			}
		}
		cc.App.ChatView.SetHeader(headerName, cc.Contacts.GetAvatar(jid.String()))
		cc.App.InfoView.SetInfo(headerName, jid.String(), cc.Contacts.GetAvatar(jid.String()))
		cc.App.InfoView.SetArchived(contact.IsArchived)
		cc.App.InfoView.SetMuted(contact.IsMuted())
	} else {
		cc.App.ChatView.SetHeader(jid.String(), cc.Contacts.GetAvatar(jid.String()))
		cc.App.InfoView.SetInfo(jid.String(), jid.String(), cc.Contacts.GetAvatar(jid.String()))
		cc.App.InfoView.SetArchived(false)
		cc.App.InfoView.SetMuted(false)
	}
	cc.DB.ClearUnreadCount(jid.String())
	if contact, err := cc.DB.GetContact(jid.String()); err == nil {
		cc.App.Sidebar.UpdateChatRow(jid.String(), contact.DisplayName(), contact.IsGroup.Valid && contact.IsGroup.Bool, 0, contact.IsPinned, contact.IsMuted())
	}

	if cc.App.ChatView != nil {
		cc.App.ChatView.Clear()
		cc.App.ChatView.ClearInput()
		cc.typingMu.Lock()
		cachedStatus := ""
		if cc.incomingPresence != nil {
			cachedStatus = cc.incomingPresence[jid.ToNonAD().String()]
		}
		cc.typingMu.Unlock()
		cc.App.ChatView.SetTopBarSubtitle(cachedStatus)
	}

	cc.RefreshMessages(jid)

	if cc.Backend != nil && cc.Backend.Client != nil {
		if cc.App.Window.IsActive() {
			cc.MarkRead(jid, []string{}, types.JID{}, time.Now())
		}
		if jid.Server != types.GroupServer {
			go func(target types.JID) {
				_ = cc.Backend.Client.SubscribePresence(context.Background(), target)
			}(jid)
		}
	}

	if jid.Server == types.GroupServer {
		cc.SyncGroupIfNeeded(jid)
	}

	glib.IdleAdd(func() {
		if cc.App.InfoFlap != nil {
			cc.App.InfoFlap.SetRevealFlap(false)
		}
		if cc.App.ChatView != nil {
			cc.App.ChatView.FocusEntry()
		}
	})
}

func (cc *ChatController) HandleSendMessage(targetJID types.JID, text string, replyToID string) {
	cc.StopTyping(targetJID)
	now := time.Now().Format("15:04")
	msgID := cc.Backend.GenerateMessageID()

	var qID, qSender, qContent string
	if replyToID != "" {
		if qm, err := cc.DB.GetMessage(replyToID); err == nil {
			qID = qm.ID
			qSender = qm.SenderJID
			qContent = qm.Content
			if qm.Type != "text" {
				qContent = "[" + strings.Title(qm.Type) + "]"
			}
		}
	}

	glib.IdleAdd(func() {
		if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
			isCont := cc.lastSender == cc.Backend.Device.ID.ToNonAD().String()
			cv.AddMessage(msgID, "", "", text, true, isCont, "pending", now, nil, qID, qSender, qContent)
			cc.lastSender = cc.Backend.Device.ID.ToNonAD().String()
			cv.ScrollToBottom()
		}
	})

	cc.DB.SaveMessage(database.Message{
		ID: msgID, ChatJID: targetJID.ToNonAD().String(), SenderJID: cc.Backend.Device.ID.ToNonAD().String(),
		Content: text, Type: "text", Timestamp: time.Now(), Status: "pending", IsFromMe: true,
		QuotedMsgID:      sql.NullString{String: qID, Valid: qID != ""},
		QuotedMsgSender:  sql.NullString{String: qSender, Valid: qSender != ""},
		QuotedMsgContent: sql.NullString{String: qContent, Valid: qContent != ""},
	})

	go func() {
		var contextInfo *waProto.ContextInfo
		if replyToID != "" {
			if qm, err := cc.DB.GetMessage(replyToID); err == nil {
				contextInfo = &waProto.ContextInfo{
					StanzaID:    proto.String(qm.ID),
					Participant: proto.String(qm.SenderJID),
					QuotedMessage: &waProto.Message{
						Conversation: proto.String(qm.Content),
					},
				}
			}
		}

		resp, err := cc.Backend.SendText(cc.ctx, targetJID, text, contextInfo, whatsmeow.SendRequestExtra{ID: types.MessageID(msgID)})
		if err != nil {
			fmt.Printf("Bridge: SendText failed for %s: %v\n", msgID, err)
			cc.DB.UpdateMessageStatus(msgID, targetJID.ToNonAD().String(), "failed")
			glib.IdleAdd(func() {
				if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
					cv.UpdateMessageStatus(msgID, "failed")
				}
			})
			return
		}

		cc.DB.UpdateMessageStatus(msgID, targetJID.ToNonAD().String(), "sent")
		cc.DB.UpdateContactTimestamp(targetJID.ToNonAD().String(), resp.Timestamp)
		glib.IdleAdd(func() {
			if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
				cv.UpdateMessageStatus(msgID, "sent")
			}
		})
	}()
}

func (cc *ChatController) HandleSendReaction(targetJID types.JID, id, emoji string) {
	msg, err := cc.DB.GetMessage(id)
	if err != nil {
		return
	}

	go func() {
		_, err := cc.Backend.SendReaction(cc.ctx, targetJID, id, msg.IsFromMe, emoji)
		if err == nil {
			cc.Messages.HandleReaction(targetJID, cc.Backend.Device.ID.ToNonAD(), emoji, id, time.Now())
		} else {
			fmt.Printf("Bridge: SendReaction failed: %v\n", err)
		}
	}()
}

func (cc *ChatController) HandlePinMessage(targetJID types.JID, id string, pin bool, duration uint32) {
	msg, err := cc.DB.GetMessage(id)
	if err != nil {
		return
	}

	go func() {
		_, err := cc.Backend.PinMessage(cc.ctx, targetJID, id, msg.IsFromMe, pin, duration)
		if err == nil {
			cc.DB.UpdateMessagePinned(id, targetJID.ToNonAD().String(), pin)
			glib.IdleAdd(func() {
				if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
					cv.UpdateMessagePinned(id, pin)
				}
			})
		} else {
			fmt.Printf("Bridge: PinMessage failed: %v\n", err)
		}
	}()
}

func (cc *ChatController) HandleRevokeMessage(targetJID types.JID, id string) {
	msg, err := cc.DB.GetMessage(id)
	if err != nil {
		return
	}

	senderJID := types.JID{}
	if cc.Backend != nil && cc.Backend.Device != nil && cc.Backend.Device.ID != nil {
		senderJID = *cc.Backend.Device.ID
	} else if msg.IsFromMe && cc.selectedJID != nil {
		senderJID = *cc.selectedJID
	}

	go func() {
		_, err := cc.Backend.RevokeMessage(cc.ctx, targetJID, senderJID, types.MessageID(id))
		if err == nil {
			_ = cc.DB.MarkMessageRevoked(id, targetJID.ToNonAD().String())
			glib.IdleAdd(func() {
				if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
					cv.UpdateMessageContent(id, "🚫 Esta mensagem foi apagada", false)
				}
			})
		} else {
			fmt.Printf("Bridge: RevokeMessage failed: %v\n", err)
		}
	}()
}

func (cc *ChatController) HandleEditMessage(targetJID types.JID, id string, newText string) {
	trimmed := strings.TrimSpace(newText)
	if trimmed == "" {
		return
	}

	go func() {
		_, err := cc.Backend.EditMessage(cc.ctx, targetJID, types.MessageID(id), trimmed)
		if err == nil {
			_ = cc.DB.UpdateMessageContent(id, targetJID.ToNonAD().String(), trimmed, true)
			glib.IdleAdd(func() {
				if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
					cv.UpdateMessageContent(id, trimmed, true)
				}
			})
		} else {
			fmt.Printf("Bridge: EditMessage failed: %v\n", err)
		}
	}()
}

func (cc *ChatController) HandleDeleteLocalMessage(targetJID types.JID, id string) {
	_ = cc.DB.DeleteMessage(id)
	glib.IdleAdd(func() {
		if cv := cc.App.GetChatViewForJID(targetJID.ToNonAD().String()); cv != nil {
			cv.RemoveMessage(id)
		}
	})
}

func (c *ChatController) HandleDetach() {
	if c.selectedJID == nil {
		return
	}
	c.HandleDetachJID(*c.selectedJID)
}

func (cc *ChatController) HandlePinChat(jidStr string, pin bool) {
	parsed, err := types.ParseJID(jidStr)
	if err != nil {
		return
	}
	_ = cc.DB.SetContactPinned(jidStr, pin)
	cc.RefreshSidebarUI()
	if cc.Backend != nil && cc.Backend.Client != nil {
		go func() {
			patch := appstate.BuildPin(parsed, pin)
			_ = cc.Backend.Client.SendAppState(context.Background(), patch)
		}()
	}
}

func (cc *ChatController) HandleArchiveChat(jidStr string, archive bool) {
	parsed, err := types.ParseJID(jidStr)
	if err != nil {
		return
	}
	_ = cc.DB.SetContactArchived(jidStr, archive)
	cc.RefreshSidebarUI()
	if cc.Backend != nil && cc.Backend.Client != nil {
		go func() {
			patch := appstate.BuildArchive(parsed, archive, time.Now(), nil)
			_ = cc.Backend.Client.SendAppState(context.Background(), patch)
		}()
	}
}

func (cc *ChatController) HandleMuteChat(jidStr string, duration time.Duration) {
	parsed, err := types.ParseJID(jidStr)
	if err != nil {
		return
	}
	cleanJID := parsed.ToNonAD().String()
	mute := duration != 0
	var mutedUntil time.Time
	if mute {
		if duration < 0 || duration >= 365*24*time.Hour {
			mutedUntil = store.MutedForever
		} else {
			mutedUntil = time.Now().Add(duration)
		}
	}
	_ = cc.DB.SetContactMuted(cleanJID, mutedUntil)
	cc.RefreshSidebarUI()
	glib.IdleAdd(func() {
		if cc.selectedJID != nil && cc.selectedJID.ToNonAD().String() == cleanJID {
			if cc.App != nil && cc.App.InfoView != nil {
				cc.App.InfoView.SetMuted(mute)
			}
		}
	})

	if cc.Backend != nil && cc.Backend.Client != nil {
		go func() {
			var patch appstate.PatchInfo
			if !mute {
				patch = appstate.BuildMute(parsed, false, 0)
			} else if mutedUntil == store.MutedForever {
				patch = appstate.BuildMute(parsed, true, 0)
			} else {
				patch = appstate.BuildMute(parsed, true, duration)
			}
			_ = cc.Backend.Client.SendAppState(context.Background(), patch)
		}()
	}
}

func (cc *ChatController) HandleMarkUnread(jidStr string, unread bool) {
	parsed, err := types.ParseJID(jidStr)
	if err != nil {
		return
	}
	_ = cc.DB.SetContactUnread(jidStr, unread)
	cc.RefreshSidebarUI()
	if cc.Backend != nil && cc.Backend.Client != nil {
		go func() {
			read := !unread
			patch := appstate.BuildMarkChatAsRead(parsed, read, time.Now(), nil)
			_ = cc.Backend.Client.SendAppState(context.Background(), patch)
		}()
	}
}

func (cc *ChatController) HandleClearChat(jidStr string) {
	_ = cc.DB.DeleteChatMessages(jidStr)
	glib.IdleAdd(func() {
		if cv := cc.App.GetChatViewForJID(jidStr); cv != nil {
			cv.Clear()
		}
	})
	cc.RefreshSidebarUI()
}

func (c *ChatController) HandleDetachJID(targetJID types.JID) {
	jidStr := targetJID.ToNonAD().String()

	if c.App != nil && c.App.DetachedWindows != nil {
		if win, ok := c.App.DetachedWindows[jidStr]; ok && win != nil {
			win.Present()
			return
		}
	}

	glib.IdleAdd(func() {
		win := adw.NewWindow()
		win.SetDefaultSize(600, 700)
		c.App.WatchActivity(win)

		cv, err := chat.NewChatView()
		if err != nil {
			fmt.Printf("Failed to create detached chat view: %v\n", err)
			return
		}

		c.App.DetachedChats[jidStr] = cv
		if c.App.DetachedWindows != nil {
			c.App.DetachedWindows[jidStr] = win
		}
		c.StopTyping(targetJID)

		var headerName string
		var avatar *gdk.Texture
		if contact, err := c.DB.GetContact(targetJID.String()); err == nil && contact != nil {
			headerName = contact.DisplayName()
			if targetJID.Server == types.GroupServer {
				headerName = "[G] " + headerName
			}
			avatar = c.Contacts.GetAvatar(targetJID.String())
		} else {
			headerName = targetJID.String()
			avatar = c.Contacts.GetAvatar(targetJID.String())
		}

		win.SetTitle(headerName + " - WhatsApp")
		cv.SetHeader(headerName, avatar)
		cv.TopBar.SetDetachAction("go-previous-symbolic", "Attach chat to main window")

		reattaching := false
		reattachFunc := func() {
			if reattaching {
				return
			}
			reattaching = true
			c.StopTyping(targetJID)
			delete(c.App.DetachedChats, jidStr)
			if c.App.DetachedWindows != nil {
				delete(c.App.DetachedWindows, jidStr)
			}
			// Tear down the bubbles explicitly: destroying the window alone
			// leaves their closure ↔ widget cycles alive.
			cv.MessageList.Clear()
			win.Close()
			memreclaim.Reclaim()
			if c.App.Sidebar != nil {
				c.App.Sidebar.SelectChat(jidStr)
			}
			c.HandleChatSelected(jidStr)
			if c.App.Window != nil {
				c.App.Window.Present()
			}
		}
		cv.OnDetach = reattachFunc

		cv.OnTyping = func() { c.StartTyping(targetJID) }
		cv.OnStopTyping = func() { c.StopTyping(targetJID) }
		cv.OnSendMessage = func(text, replyToID string) { c.HandleSendMessage(targetJID, text, replyToID) }
		cv.OnPasteImage = func(tex *gdk.Texture, caption ...string) { c.HandlePasteImage(targetJID, tex, caption...) }
		cv.OnSendFile = func(path string, caption ...string) { c.HandleSendFile(targetJID, path, caption...) }
		cv.OnSendSticker = func(item database.StickerItem) { c.HandleSendSticker(targetJID, item) }
		cv.OnSendStickerFile = func(path string) { c.HandleSendStickerFile(targetJID, path) }
		cv.OnToggleFavoriteSticker = func(item database.StickerItem, isFav bool) { c.HandleToggleFavoriteSticker(item, isFav) }
		cv.OnDeleteStickerHistory = func(id string) { _ = c.DB.DeleteStickerHistory(id) }
		cv.OnSyncFavorites = func() {
			if c.Backend != nil {
				go func() {
					_ = c.Backend.FetchFavoriteStickers(c.ctx)
				}()
			}
		}
		cv.IsStickerFavorite = func(id, path string) bool {
			fav, _ := c.DB.IsStickerFavorite(id)
			if !fav && path != "" {
				fav, _ = c.DB.IsStickerFavorite(path)
			}
			return fav
		}
		cv.LoadFavorites = func() []database.StickerItem {
			items, _ := c.DB.GetFavoriteStickers(100)
			return items
		}
		cv.LoadHistory = func() []database.StickerItem {
			items, _ := c.DB.GetStickerHistory(60)
			return items
		}
		cv.OnSendReaction = func(id, emoji string) { c.HandleSendReaction(targetJID, id, emoji) }
		cv.OnLoadOlder = func() {
			if !cv.IsSearching {
				c.LoadOlderMessages(targetJID.ToNonAD().String(), "")
			}
		}
		cv.OnLoadMessageRequest = func(id string) {
			if !cv.IsSearching {
				c.LoadOlderMessages(targetJID.ToNonAD().String(), id)
			}
		}
		cv.OnSearchMessages = func(query string) { c.RenderMessageSearch(targetJID.ToNonAD().String(), query) }
		cv.OnCancelSearch = func() { c.CancelMessageSearch(targetJID.ToNonAD().String()) }
		cv.OnCancelSearchAndJump = func(id string) { c.CancelMessageSearchAndJump(targetJID.ToNonAD().String(), id) }
		cv.OnSearchResultClick = func(id string) {
			glib.IdleAdd(func() { cv.SearchBar.Close() })
			c.CancelMessageSearchAndJump(targetJID.ToNonAD().String(), id)
		}
		cv.OnMentionClick = func(mjid string) {
			glib.IdleAdd(func() {
				if c.App.Sidebar != nil {
					c.App.Sidebar.SelectChat(mjid)
					c.HandleChatSelected(mjid)
				}
			})
		}
		cv.OnSendPollVote = func(msgID string, senderJID string, isFromMe bool, selectedOptions []string) {
			sender, _ := types.ParseJID(senderJID)
			c.Backend.SendPollVote(context.Background(), targetJID, msgID, sender, isFromMe, selectedOptions)
		}
		cv.OnPinMessage = func(id string, pin bool, duration uint32) { c.HandlePinMessage(targetJID, id, pin, duration) }
		cv.OnEditMessage = func(id, newText string) { c.HandleEditMessage(targetJID, id, newText) }
		cv.OnRevokeMessage = func(id string) { c.HandleRevokeMessage(targetJID, id) }
		cv.OnDeleteLocalMessage = func(id string) { c.HandleDeleteLocalMessage(targetJID, id) }
		cv.OnDownloadMedia = c.HandleDownloadMedia
		cv.OnOpenImage = c.HandleOpenImage
		cv.OnForwardMessages = func(msgIDs []string) {
			contacts := c.GetForwardContactItems()
			glib.IdleAdd(func() {
				chat.ShowForwardDialog(&win.Window, contacts, func(targetJIDs []string) {
					c.HandleForwardMessages(targetJIDs, msgIDs)
				})
			})
		}
		cv.OnReconnect = func() {
			if c.Backend != nil {
				go func() {
					glib.IdleAdd(func() {
						cv.SetConnectionStatus("Connecting to WhatsApp...", false)
					})
					_ = c.Backend.Connect()
				}()
			}
		}

		win.Connect("notify::is-active", func() {
			if win.IsActive() {
				c.HandleUserActivity()
				if c.Backend != nil && c.Backend.Client != nil {
					c.MarkRead(targetJID, []string{}, types.JID{}, time.Now())
				}
			}
		})

		win.SetContent(cv.Box)
		win.Show()
		glib.IdleAdd(func() {
			cv.FocusEntry()
		})

		win.Connect("close-request", func() bool {
			if reattaching {
				return false
			}
			c.StopTyping(targetJID)
			delete(c.App.DetachedChats, jidStr)
			if c.App.DetachedWindows != nil {
				delete(c.App.DetachedWindows, jidStr)
			}
			// Tear down the bubbles explicitly (see reattachFunc); Clear also
			// schedules the reclaim that frees them.
			cv.MessageList.Clear()
			memdiag.Event("close detached " + jidStr)
			return false
		})

		c.RefreshMessages(targetJID)

		c.App.ChatView.SetNoConversation()
		c.App.ActiveMainJID = ""
		c.selectedJID = nil
		if c.App.Sidebar != nil {
			c.App.Sidebar.ClearSelection()
		}
	})
}

func (cc *ChatController) RefreshMessages(jid types.JID) {
	go func() {
		jids := cc.GetChatJIDs(jid.ToNonAD().String())

		msgs, err := cc.DB.GetMessages(jids, 50)
		if err != nil {
			fmt.Printf("Controller: GetMessages failed: %v\n", err)
			return
		}

		if len(msgs) > 0 {
			cc.OldestMessageTimes[jid.ToNonAD().String()] = msgs[0].Timestamp
		}

		var uiMsgs []events.UIMessage
		var lastSender string
		var localLastDateStr string

		for _, m := range msgs {
			sName := ""
			var av *gdk.Texture
			isCont := m.SenderJID == lastSender

			if jid.Server == types.GroupServer && !m.IsFromMe {
				if !isCont {
					sName = cc.Contacts.ResolveSenderName(m.SenderJID)
					av = cc.Contacts.GetAvatarNoFetch(m.SenderJID)
				}
			}
			lastSender = m.SenderJID

			dateStr := cc.Mapper.FormatMessageDate(m.Timestamp)
			tStr := m.Timestamp.Format("15:04")

			uiMsg := cc.Mapper.MapMessage(m, sName, tStr, av, isCont)
			if dateStr != localLastDateStr {
				uiMsg.DateSeparator = dateStr
				localLastDateStr = dateStr
			} else {
				uiMsg.DateSeparator = ""
			}
			uiMsgs = append(uiMsgs, uiMsg)
		}

		if len(uiMsgs) > 0 {
			cc.lastDateStr = localLastDateStr
		}

		cc.EventBus.Publish(events.Event{
			Type: events.EventChatMessagesLoaded,
			Data: events.ChatMessagesPayload{
				JID:      jid.ToNonAD().String(),
				Messages: uiMsgs,
				Append:   false,
			},
		})
	}()
}

func (cc *ChatController) GetForwardContactItems() []chat.ForwardContactItem {
	dbContacts, err := cc.DB.GetAllContacts(cc.activeProfileID, 500)
	if err != nil {
		return nil
	}
	var items []chat.ForwardContactItem
	for _, c := range dbContacts {
		if c.IsArchived {
			continue
		}
		isGroup := c.IsGroup.Valid && c.IsGroup.Bool
		parsedJID, _ := types.ParseJID(c.JID)
		avatar := cc.Contacts.GetAvatar(parsedJID.String())

		items = append(items, chat.ForwardContactItem{
			JID:     c.JID,
			Name:    c.DisplayName(),
			IsGroup: isGroup,
			Avatar:  avatar,
		})
	}
	return items
}

func (cc *ChatController) HandleForwardMessages(targetJIDStrs []string, msgIDs []string) {
	go func() {
		for _, targetStr := range targetJIDStrs {
			targetJID, err := types.ParseJID(targetStr)
			if err != nil {
				continue
			}
			targetJID = cc.Messages.ResolveJID(targetJID)
			chatJID := targetJID.ToNonAD().String()

			for _, msgID := range msgIDs {
				dbMsg, err := cc.DB.GetMessage(msgID)
				if err != nil {
					continue
				}

				resp, err := cc.Backend.ForwardMessage(cc.ctx, targetJID, *dbMsg)
				if err != nil {
					fmt.Printf("Bridge: Failed to forward message %s to %s: %v\n", msgID, targetStr, err)
					continue
				}

				newMsg := database.Message{
					ID:              resp.ID,
					ChatJID:         chatJID,
					SenderJID:       cc.Backend.Device.ID.ToNonAD().String(),
					Content:         dbMsg.Content,
					Caption:         dbMsg.Caption,
					Type:            dbMsg.Type,
					Timestamp:       resp.Timestamp,
					Status:          "sent",
					IsFromMe:        true,
					Thumbnail:       dbMsg.Thumbnail,
					MediaURL:        dbMsg.MediaURL,
					MediaDirectPath: dbMsg.MediaDirectPath,
					MediaKey:        dbMsg.MediaKey,
					MediaMimetype:   dbMsg.MediaMimetype,
					MediaEncSHA256:  dbMsg.MediaEncSHA256,
					MediaSHA256:     dbMsg.MediaSHA256,
					MediaLength:     dbMsg.MediaLength,
					MediaWidth:      dbMsg.MediaWidth,
					MediaHeight:     dbMsg.MediaHeight,
					IsForwarded:     true,
				}

				cc.DB.SaveMessage(newMsg)
				cc.DB.UpdateContactTimestamp(chatJID, resp.Timestamp)

				if cc.selectedJID != nil && cc.selectedJID.ToNonAD().String() == chatJID {
					tStr := resp.Timestamp.Format("15:04")
					isCont := cc.lastSender == cc.Backend.Device.ID.ToNonAD().String()
					uiMsg := cc.Mapper.MapMessage(newMsg, "", tStr, nil, isCont)
					cc.lastSender = cc.Backend.Device.ID.ToNonAD().String()

					glib.IdleAdd(func() {
						if cv := cc.App.GetChatViewForJID(chatJID); cv != nil {
							if uiMsg.Type == "text" {
								cv.AddMessage(uiMsg.ID, uiMsg.JID, uiMsg.SenderName, uiMsg.Content, uiMsg.IsFromMe, uiMsg.IsContinuation, uiMsg.Status, uiMsg.TimeString, uiMsg.Avatar, "", "", "")
							} else if uiMsg.Type == "image" {
								var texImg, texThumb *gdk.Texture
								texThumb = bytesToTexture(uiMsg.Thumbnail)
								if uiMsg.DocumentPath != "" {
									texImg = media.LoadTextureAtSize(uiMsg.DocumentPath, media.MaxDisplaySize, media.MaxDisplaySize)
								}
								cv.AddImage(uiMsg.ID, uiMsg.JID, uiMsg.SenderName, uiMsg.Content, texImg, texThumb, uiMsg.DocumentPath, uiMsg.IsFromMe, uiMsg.IsContinuation, uiMsg.Status, uiMsg.TimeString, uiMsg.Avatar, "", "", "", uiMsg.MediaWidth, uiMsg.MediaHeight)
							} else {
								cv.AddMessage(uiMsg.ID, uiMsg.JID, uiMsg.SenderName, uiMsg.Content, uiMsg.IsFromMe, uiMsg.IsContinuation, uiMsg.Status, uiMsg.TimeString, uiMsg.Avatar, "", "", "")
							}
							cv.UpdateMessageForwarded(uiMsg.ID, true)
							cv.ScrollToBottom()
						}
					})
				}

				cc.EventBus.Publish(events.Event{
					Type: events.EventChatUpdated,
					Data: chatJID,
				})
			}
		}
	}()
}
