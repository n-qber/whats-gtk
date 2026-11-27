package memdiag

// #cgo pkg-config: gobject-2.0
// #include <glib-object.h>
//
// static void memdiag_walk(GType t, GArray *out) {
// 	g_array_append_val(out, t);
// 	guint n = 0;
// 	GType *children = g_type_children(t, &n);
// 	for (guint i = 0; i < n; i++)
// 		memdiag_walk(children[i], out);
// 	g_free(children);
// }
//
// // memdiag_object_types returns G_TYPE_OBJECT and every registered
// // subclass. Free the result with g_free.
// static GType *memdiag_object_types(guint *n) {
// 	GArray *a = g_array_new(FALSE, FALSE, sizeof(GType));
// 	memdiag_walk(G_TYPE_OBJECT, a);
// 	*n = a->len;
// 	return (GType *)g_array_free(a, FALSE);
// }
import "C"

import (
	"os"
	"strings"
	"unsafe"
)

// instanceCounting reports whether GLib counts instances per type. It must be
// enabled through the environment before GLib initializes, so it cannot be
// turned on from here.
var instanceCounting = strings.Contains(os.Getenv("GOBJECT_DEBUG"), "instance-count")

// liveGObjects returns the number of live instances per GObject type, leaving
// out types with none. It is empty unless GOBJECT_DEBUG=instance-count.
func liveGObjects() map[string]int {
	out := map[string]int{}
	if !instanceCounting {
		return out
	}
	var n C.guint
	types := C.memdiag_object_types(&n)
	defer C.g_free(C.gpointer(types))
	for _, t := range unsafe.Slice(types, int(n)) {
		count := int(C.g_type_get_instance_count(t))
		if count > 0 {
			out[C.GoString(C.g_type_name(t))] = count
		}
	}
	return out
}
