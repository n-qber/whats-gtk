// Package memreclaim returns native (C) memory held by GTK objects to the OS.
//
// gotk4 frees a GObject only after the Go finalizer of its wrapper runs, which
// needs a couple of GC cycles plus a main-loop iteration (and one more round
// per level of a removed widget tree). Almost all of this app's memory lives
// in C — textures, pixbufs, widgets — while the Go heap stays small, so Go's
// GC is rarely triggered and that garbage can pile up for minutes. This
// package forces the collection when it matters: after big teardowns (closing
// a chat) and after a lot of native allocation.
package memreclaim

import (
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// pressureThreshold is how many bytes of native allocations (as reported
	// through NoteNativeAlloc) trigger an automatic Reclaim.
	pressureThreshold = 64 << 20

	// gcRounds is the number of GC cycles per reclaim. Each round lets gotk4
	// finalize one more level of objects (its finalizers re-arm once and
	// release the GObject on the main loop).
	gcRounds = 3

	// roundDelay leaves the GTK main loop time to run the queued
	// remove_toggle_ref calls between GC rounds.
	roundDelay = 150 * time.Millisecond

	// debounce coalesces bursts of Reclaim calls into one pass.
	debounce = 500 * time.Millisecond
)

var (
	pending   atomic.Int64
	mu        sync.Mutex
	scheduled bool
)

// NoteNativeAlloc records bytes allocated outside the Go heap (e.g. decoded
// pixels). Once enough accumulate, a Reclaim is scheduled so Go's GC keeps up
// with native memory pressure it cannot see on its own.
func NoteNativeAlloc(bytes int64) {
	if bytes <= 0 {
		return
	}
	if pending.Add(bytes) >= pressureThreshold {
		Reclaim()
	}
}

// Reclaim schedules a debounced background pass that runs several GC cycles,
// so released GTK objects are actually finalized, and then hands freed heap
// pages back to the OS. Safe to call from any goroutine.
func Reclaim() {
	mu.Lock()
	if scheduled {
		mu.Unlock()
		return
	}
	scheduled = true
	mu.Unlock()

	go func() {
		time.Sleep(debounce)

		mu.Lock()
		scheduled = false
		mu.Unlock()
		ReclaimNow()
	}()
}

// ReclaimNow runs a reclaim pass synchronously. It blocks for about
// gcRounds×roundDelay and must not be called from the GTK main thread (the
// main loop has to run between rounds).
func ReclaimNow() {
	pending.Store(0)
	for i := 0; i < gcRounds; i++ {
		runtime.GC()
		time.Sleep(roundDelay)
	}
	debug.FreeOSMemory()
	trimNativeHeap()
}
