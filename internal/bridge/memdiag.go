package bridge

import (
	"whats-gtk/internal/memdiag"

	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// memProbeChats is how many recent chats the memory probe cycles through.
const memProbeChats = 10

// setupMemDiag registers the bridge's caches and maps as memdiag gauges and
// starts the memory probe if requested. No-op unless memdiag is enabled.
func (br *Bridge) setupMemDiag() {
	if !memdiag.Enabled() {
		return
	}
	cc, cs, ms, app := br.Chat, br.Contacts, br.Media, br.App

	if app != nil {
		memdiag.RegisterUIGauge("ui.detached_windows", func() int { return len(app.DetachedWindows) })
		memdiag.RegisterUIGauge("ui.message_rows", func() int {
			n := 0
			if app.ChatView != nil && app.ChatView.MessageList != nil {
				n += len(app.ChatView.MessageList.MessageRows)
			}
			for _, cv := range app.DetachedChats {
				if cv != nil && cv.MessageList != nil {
					n += len(cv.MessageList.MessageRows)
				}
			}
			return n
		})
		memdiag.RegisterUIGauge("ui.listbox_children", func() int {
			if app.ChatView == nil || app.ChatView.MessageList == nil {
				return 0
			}
			n := 0
			for c := app.ChatView.MessageList.ListBox.FirstChild(); c != nil; c = gtk.BaseWidget(c).NextSibling() {
				n++
			}
			return n
		})
	}

	if cc != nil {
		memdiag.RegisterUIGauge("chat.oldest_message_times", func() int { return len(cc.OldestMessageTimes) })
		memdiag.RegisterGauge("chat.typing_states", func() int {
			cc.typingMu.Lock()
			defer cc.typingMu.Unlock()
			return len(cc.typingStates)
		})
		memdiag.RegisterGauge("chat.incoming_typing_timers", func() int {
			cc.typingMu.Lock()
			defer cc.typingMu.Unlock()
			return len(cc.incomingTypingTimers)
		})
		memdiag.RegisterGauge("chat.incoming_presence", func() int {
			cc.typingMu.Lock()
			defer cc.typingMu.Unlock()
			return len(cc.incomingPresence)
		})
		memdiag.RegisterGauge("chat.cached_group_info", func() int {
			cc.groupMutex.RLock()
			defer cc.groupMutex.RUnlock()
			return len(cc.cachedGroupInfo)
		})
	}

	if cs != nil {
		memdiag.RegisterGauge("contacts.avatar_cache", func() int {
			cs.mutex.Lock()
			defer cs.mutex.Unlock()
			return cs.avatarCache.order.Len()
		})
		memdiag.RegisterGauge("contacts.pending_fetch", func() int {
			cs.mutex.Lock()
			defer cs.mutex.Unlock()
			return len(cs.pendingFetch)
		})
		memdiag.RegisterGauge("contacts.failed_fetch", func() int {
			cs.mutex.Lock()
			defer cs.mutex.Unlock()
			return len(cs.failedFetch)
		})
		memdiag.RegisterGauge("contacts.name_cache", func() int {
			cs.nameMutex.RLock()
			defer cs.nameMutex.RUnlock()
			return len(cs.nameCache)
		})
		memdiag.RegisterGauge("contacts.avatar_queue", func() int { return len(cs.avatarQueue) })
	}

	if ms != nil {
		memdiag.RegisterGauge("media.in_flight", func() int {
			ms.mu.Lock()
			defer ms.mu.Unlock()
			return len(ms.inFlight)
		})
		memdiag.RegisterGauge("media.failed_cooldown", func() int {
			ms.mu.Lock()
			defer ms.mu.Unlock()
			return len(ms.failedCooldown)
		})
		memdiag.RegisterGauge("media.queue", func() int { return len(ms.mediaQueue) })
	}

	if rounds := memdiag.ProbeRounds(); rounds > 0 && cc != nil && br.DB != nil {
		memdiag.StartProbe(rounds, func() []string {
			contacts, err := br.DB.GetAllContacts(cc.activeProfileID, memProbeChats)
			if err != nil {
				return nil
			}
			jids := make([]string, 0, len(contacts))
			for _, c := range contacts {
				jids = append(jids, c.JID)
			}
			return jids
		}, func(jid string) {
			if app != nil && app.Sidebar != nil {
				app.Sidebar.SelectChat(jid)
			}
			cc.HandleChatSelected(jid)
		})
	}
}
