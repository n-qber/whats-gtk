// Package gtkutil holds small GTK helpers that gotk4 does not expose.
package gtkutil

// #cgo pkg-config: gtk4
// #include <gtk/gtk.h>
//
// static void gtkutil_disconnect_type(gpointer obj, GType type) {
// 	guint n = 0;
// 	guint *ids = g_signal_list_ids(type, &n);
// 	for (guint i = 0; i < n; i++)
// 		g_signal_handlers_disconnect_matched(obj, G_SIGNAL_MATCH_ID, ids[i], 0, NULL, NULL, NULL);
// 	g_free(ids);
// }
//
// // Disconnects every handler connected to obj, for all signals of its type,
// // ancestors and interfaces. Unlike dispose, this leaves the object usable.
// static void gtkutil_disconnect_all(gpointer obj) {
// 	for (GType t = G_OBJECT_TYPE(obj); t != 0; t = g_type_parent(t)) {
// 		gtkutil_disconnect_type(obj, t);
// 		guint ni = 0;
// 		GType *ifaces = g_type_interfaces(t, &ni);
// 		for (guint i = 0; i < ni; i++)
// 			gtkutil_disconnect_type(obj, ifaces[i]);
// 		g_free(ifaces);
// 	}
// }
//
// static void gtkutil_collect(GtkWidget *w, GPtrArray *out) {
// 	g_ptr_array_add(out, g_object_ref(w));
// 	GListModel *ctrls = gtk_widget_observe_controllers(w);
// 	guint n = g_list_model_get_n_items(ctrls);
// 	for (guint i = 0; i < n; i++)
// 		g_ptr_array_add(out, g_list_model_get_item(ctrls, i)); // returns a ref
// 	g_object_unref(ctrls);
// 	for (GtkWidget *c = gtk_widget_get_first_child(w); c; c = gtk_widget_get_next_sibling(c))
// 		gtkutil_collect(c, out);
// }
//
// static void gtkutil_sever_tree(GtkWidget *root) {
// 	GPtrArray *all = g_ptr_array_new_with_free_func(g_object_unref);
// 	gtkutil_collect(root, all);
// 	for (guint i = 0; i < all->len; i++) {
// 		gpointer o = all->pdata[i];
// 		// Popovers attached with gtk_widget_set_parent are never unparented
// 		// by their parent's dispose; GTK would then finalize the parent with
// 		// the popover still pointing at it (use-after-free).
// 		if (GTK_IS_POPOVER(o) && gtk_widget_get_parent(GTK_WIDGET(o)) != NULL)
// 			gtk_widget_unparent(GTK_WIDGET(o));
// 		gtkutil_disconnect_all(o);
// 	}
// 	g_ptr_array_unref(all);
// }
import "C"

import (
	"unsafe"

	coreglib "github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// SeverTree prepares a widget tree that was removed from the UI for good so
// that it can actually be freed:
//
//   - it disconnects every signal handler on every widget and event
//     controller in the tree. Handlers on a bubble's child widgets capture
//     the bubble's Go struct, which holds wrappers of the bubble's widgets;
//     gotk4 keeps the closures of objects that C still references as GC
//     roots, so without this the tree keeps itself alive forever (closure →
//     Go struct → wrapper → GTK tree → child → closure);
//   - it unparents popovers attached with SetParent, which GTK would
//     otherwise finalize with a dangling parent.
//
// The objects stay valid (unlike g_object_run_dispose or coreglib.Destroy),
// so late callbacks that still hold a wrapper (timers, async loads) are safe;
// they just no longer get signals. Call it after removing w from its parent,
// so unmap handlers have run. Must be called on the GTK main thread.
func SeverTree(w gtk.Widgetter) {
	if w == nil {
		return
	}
	base := coreglib.BaseObject(w)
	if base == nil || base.Native() == 0 {
		return
	}
	C.gtkutil_sever_tree((*C.GtkWidget)(unsafe.Pointer(base.Native())))
}
