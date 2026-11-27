package memdiag

// #cgo pkg-config: gobject-2.0
// #include <glib-object.h>
//
// #define MEMDIAG_MAX_KINDS 32
// static gint memdiag_finalized[MEMDIAG_MAX_KINDS];
//
// static void memdiag_on_finalize(gpointer data, GObject *where) {
// 	g_atomic_int_inc(&memdiag_finalized[GPOINTER_TO_UINT(data)]);
// }
//
// static void memdiag_weak_ref(gpointer obj, guint kind) {
// 	g_object_weak_ref(G_OBJECT(obj), memdiag_on_finalize, GUINT_TO_POINTER(kind));
// }
//
// static gint memdiag_finalized_count(guint kind) {
// 	return g_atomic_int_get(&memdiag_finalized[kind]);
// }
import "C"

import (
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	coreglib "github.com/diamondburned/gotk4/pkg/core/glib"
)

// Live-object tracking that works on any GLib build (GOBJECT_DEBUG
// instance counts need a GLib built with debug, which Nix's is not).
//
// TrackObject counts C GObjects until GLib really finalizes them (weak ref),
// TrackGo counts Go values until Go's GC finalizes them. Comparing the two for
// the same thing tells whether a leak is held from Go (both stay up) or from
// C (Go side freed, C object alive).

const maxKinds = 32

type kind struct {
	idx     uint
	created atomic.Int64
	freed   atomic.Int64 // Go finalizers only
}

var (
	kindsMu sync.Mutex
	kinds   = map[string]*kind{}
)

func getKind(name string, gobj bool) *kind {
	kindsMu.Lock()
	defer kindsMu.Unlock()
	if k, ok := kinds[name]; ok {
		return k
	}
	if len(kinds) >= maxKinds {
		return nil
	}
	k := &kind{idx: uint(len(kinds))}
	kinds[name] = k
	if gobj {
		RegisterGauge("live.gobj."+name, func() int {
			return int(k.created.Load()) - int(C.memdiag_finalized_count(C.guint(k.idx)))
		})
	} else {
		RegisterGauge("live.go."+name, func() int {
			return int(k.created.Load() - k.freed.Load())
		})
	}
	return k
}

// TrackObject counts obj as live under name until GLib finalizes it. No-op
// unless diagnostics are enabled.
func TrackObject(name string, obj coreglib.Objector) {
	if !enabled || obj == nil {
		return
	}
	if v := reflect.ValueOf(obj); v.Kind() == reflect.Pointer && v.IsNil() {
		return
	}
	base := coreglib.BaseObject(obj)
	if base == nil || base.Native() == 0 {
		return
	}
	k := getKind(name, true)
	if k == nil {
		return
	}
	k.created.Add(1)
	C.memdiag_weak_ref(C.gpointer(unsafe.Pointer(base.Native())), C.guint(k.idx))
}

// TrackGo counts ptr (a pointer to a heap value without its own finalizer)
// as live under name until Go's GC finalizes it. No-op unless enabled.
func TrackGo[T any](name string, ptr *T) {
	if !enabled || ptr == nil {
		return
	}
	k := getKind(name, false)
	if k == nil {
		return
	}
	k.created.Add(1)
	runtime.SetFinalizer(ptr, func(*T) { k.freed.Add(1) })
}
