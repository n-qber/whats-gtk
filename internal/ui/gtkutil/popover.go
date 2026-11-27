package gtkutil

import (
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// PopupTransient attaches a one-shot popover (a context menu built per
// click) to parent, shows it, and detaches it once it closes.
//
// A popover attached with SetParent must be unparented before its parent is
// finalized, or GTK frees the parent with the popover still pointing at it.
// Detaching on close also stops every click from piling up another hidden
// popover on the widget.
func PopupTransient(p *gtk.Popover, parent gtk.Widgetter) {
	p.SetParent(parent)
	p.ConnectClosed(func() {
		// Unparent from an idle callback: the popover is still finishing its
		// own close sequence while "closed" is emitted.
		glib.IdleAdd(func() {
			if p.Parent() != nil {
				p.Unparent()
			}
		})
	})
	p.Popup()
}

// UnparentOnDestroy detaches child (attached with SetParent) when parent is
// destroyed, for long-lived popovers owned by a widget that can go away.
func UnparentOnDestroy(child, parent gtk.Widgetter) {
	gtk.BaseWidget(parent).ConnectDestroy(func() {
		if gtk.BaseWidget(child).Parent() != nil {
			gtk.BaseWidget(child).Unparent()
		}
	})
}
