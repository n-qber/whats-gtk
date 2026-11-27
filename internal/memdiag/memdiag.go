// Package memdiag measures where the app's memory lives, so leaks can be
// pinned to a layer (native heap, GPU mappings, GObject types, goroutines,
// app caches) instead of guessed from the RSS total.
//
// It is off unless WHATS_GTK_MEMDIAG=1. Per-type GObject counts additionally
// need GOBJECT_DEBUG=instance-count in the environment (`make memdiag` sets
// both). When enabled:
//
//   - every chat switch (Event) logs a one-line diff of the settled state
//     against the previous switch;
//   - SIGUSR1 writes a full report to <data dir>/memdiag/snap-<n>.txt;
//   - WHATS_GTK_MEMPROBE=<rounds> cycles through recent chats automatically
//     and writes <data dir>/memdiag/probe-report.txt (see StartProbe).
package memdiag

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"whats-gtk/internal/logger"
	"whats-gtk/internal/memdiag/memstat"
	"whats-gtk/internal/memreclaim"

	"github.com/diamondburned/gotk4/pkg/glib/v2"
)

const (
	// settleDelay is how long after a chat switch the state is measured, so
	// the new chat has loaded and the old one's teardown is queued.
	settleDelay = 2500 * time.Millisecond

	// uiGaugeTimeout bounds the wait for the main loop when reading UI
	// gauges, so a busy or not-yet-running loop can't stall a snapshot.
	uiGaugeTimeout = 2 * time.Second
)

var enabled = func() bool {
	v := os.Getenv("WHATS_GTK_MEMDIAG")
	return v == "1" || v == "true"
}()

// Enabled reports whether memory diagnostics are on.
func Enabled() bool { return enabled }

type gauge struct {
	name string
	fn   func() int
	ui   bool
}

var (
	gaugesMu  sync.Mutex
	gauges    []gauge
	gaugeSets []func() map[string]int
)

// RegisterGaugeSet adds a function returning several named gauges at once.
// It is called from a background goroutine and must do its own locking.
func RegisterGaugeSet(fn func() map[string]int) {
	gaugesMu.Lock()
	gaugeSets = append(gaugeSets, fn)
	gaugesMu.Unlock()
}

// RegisterGauge adds a named size reported in every snapshot. fn is called
// from a background goroutine and must do its own locking.
func RegisterGauge(name string, fn func() int) {
	gaugesMu.Lock()
	gauges = append(gauges, gauge{name: name, fn: fn})
	gaugesMu.Unlock()
}

// RegisterUIGauge is like RegisterGauge, but fn is called on the GTK main
// loop, so it may touch widgets and UI-owned maps.
func RegisterUIGauge(name string, fn func() int) {
	gaugesMu.Lock()
	gauges = append(gauges, gauge{name: name, fn: fn, ui: true})
	gaugesMu.Unlock()
}

var (
	// takeMu serializes reclaim+snapshot passes.
	takeMu sync.Mutex
	seq    int
	dir    string

	stateMu  sync.Mutex
	base     *memstat.Snapshot // first snapshot
	last     *memstat.Snapshot // last snapshot logged by Event
	eventGen int
	probing  bool
)

// Init starts the diagnostics when enabled: it takes a baseline snapshot and
// installs the SIGUSR1 report handler.
func Init(dataDir string) {
	if !enabled {
		return
	}
	dir = filepath.Join(dataDir, "memdiag")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[MemDiag] cannot create %s: %v", dir, err)
	}

	for src := logger.TextureSourceAvatar; src <= logger.TextureSourceCall; src++ {
		name := "textures.active." + src.String()
		RegisterGauge(name, func() int {
			return int(logger.GetTextureStats()[src.String()].CurrentlyActive)
		})
	}
	RegisterGauge("animations.active", func() int {
		active, _, _, _ := logger.GetAnimationStats()
		return int(active)
	})

	counting := "requested (only works with a debug build of GLib; live.* gauges work everywhere)"
	if !instanceCounting {
		counting = "OFF (set GOBJECT_DEBUG=instance-count)"
	}
	log.Printf("[MemDiag] enabled; GObject type counts %s; reports in %s; `kill -USR1 %d` for a full report",
		counting, dir, os.Getpid())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGUSR1)
	go func() {
		for range sig {
			path, err := WriteReport("SIGUSR1")
			if err != nil {
				log.Printf("[MemDiag] report failed: %v", err)
			} else {
				log.Printf("[MemDiag] report written to %s", path)
			}
		}
	}()
}

// Event records that something which should free memory happened (chat
// switch, window closed). After settleDelay it reclaims and logs the diff
// against the previous event. Bursts collapse into one measurement.
func Event(label string) {
	if !enabled {
		return
	}
	stateMu.Lock()
	if probing {
		stateMu.Unlock()
		return
	}
	eventGen++
	gen := eventGen
	stateMu.Unlock()

	go func() {
		time.Sleep(settleDelay)
		stateMu.Lock()
		superseded := gen != eventGen
		stateMu.Unlock()
		if superseded {
			return
		}

		s := settle(label)

		stateMu.Lock()
		prev := last
		last = s
		stateMu.Unlock()
		if prev != nil {
			log.Printf("[MemDiag] %s", memstat.SummaryLine(prev, s))
		} else {
			log.Printf("[MemDiag] #%d %s | first event, RSS %dMB, %d GObjects, %d goroutines",
				s.Seq, s.Label, s.Rss["total"]/1024, len(s.GObjects), s.Goroutines)
		}
	}()
}

// WriteReport takes a snapshot and writes the full report (with the diff
// against the first snapshot) to the memdiag directory.
func WriteReport(label string) (string, error) {
	s := settle(label)
	stateMu.Lock()
	b := base
	stateMu.Unlock()

	var buf bytes.Buffer
	memstat.WriteReport(&buf, b, s)
	buf.WriteString("\n-- raw goroutine dump --\n")
	buf.Write(goroutineDump())

	path := filepath.Join(dir, fmt.Sprintf("snap-%d.txt", s.Seq))
	return path, os.WriteFile(path, buf.Bytes(), 0o644)
}

// settle frees what can be freed and then measures, so snapshots show memory
// that is actually retained rather than garbage awaiting collection. Must not
// run on the GTK main thread.
func settle(label string) *memstat.Snapshot {
	takeMu.Lock()
	defer takeMu.Unlock()
	memreclaim.ReclaimNow()
	return take(label)
}

func take(label string) *memstat.Snapshot {
	seq++
	s := &memstat.Snapshot{
		Seq:        seq,
		Time:       time.Now(),
		Label:      label,
		Malloc:     readMalloc(),
		GObjects:   liveGObjects(),
		Goroutines: runtime.NumGoroutine(),
		Gauges:     readGauges(),
	}
	if f, err := os.Open("/proc/self/smaps"); err == nil {
		s.Rss, _ = memstat.ParseSmaps(f)
		f.Close()
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	s.GoHeapInuse, s.GoSys, s.NumGC = m.HeapInuse, m.Sys, m.NumGC
	s.GoroutineGroups = memstat.GroupGoroutines(goroutineDump())

	stateMu.Lock()
	if base == nil {
		base = s
	}
	stateMu.Unlock()
	return s
}

func goroutineDump() []byte {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return buf[:n]
		}
		buf = make([]byte, 2*len(buf))
	}
}

func readGauges() map[string]int {
	gaugesMu.Lock()
	gs := append([]gauge(nil), gauges...)
	sets := append([]func() map[string]int(nil), gaugeSets...)
	gaugesMu.Unlock()

	out := make(map[string]int, len(gs))
	for _, set := range sets {
		for k, v := range set() {
			out[k] = v
		}
	}
	var ui []gauge
	for _, g := range gs {
		if g.ui {
			ui = append(ui, g)
		} else {
			out[g.name] = g.fn()
		}
	}
	if len(ui) == 0 {
		return out
	}

	done := make(chan map[string]int, 1)
	glib.IdleAdd(func() {
		vals := make(map[string]int, len(ui))
		for _, g := range ui {
			vals[g.name] = g.fn()
		}
		done <- vals
	})
	select {
	case vals := <-done:
		for k, v := range vals {
			out[k] = v
		}
	case <-time.After(uiGaugeTimeout):
		out["ui_gauges_timed_out"] = 1
	}
	return out
}
