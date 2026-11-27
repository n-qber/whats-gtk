//go:build linux && cgo

package memreclaim

/*
#include <malloc.h>

static void memreclaim_limit_arenas(void) {
#ifdef M_ARENA_MAX
	mallopt(M_ARENA_MAX, 2);
#endif
}

static void memreclaim_trim(void) {
	malloc_trim(0);
}
*/
import "C"

func init() {
	// Pixbufs are decoded on many cgo threads; by default glibc gives each
	// thread its own arena (up to 8×cores), and freed chunks stay resident
	// in all of them. Two arenas are plenty for this workload.
	C.memreclaim_limit_arenas()
}

// trimNativeHeap returns free glibc heap pages to the OS.
func trimNativeHeap() {
	C.memreclaim_trim()
}
