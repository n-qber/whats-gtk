package memdiag

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"whats-gtk/internal/memdiag/memstat"

	"github.com/diamondburned/gotk4/pkg/glib/v2"
)

const (
	probeInterval     = 3 * time.Second
	probeDefaultDelay = 30 * time.Second
	probeDrainPasses  = 10
)

// ProbeRounds returns the number of rounds requested with
// WHATS_GTK_MEMPROBE, or 0 when the probe is off.
func ProbeRounds() int {
	if !enabled {
		return 0
	}
	n, _ := strconv.Atoi(os.Getenv("WHATS_GTK_MEMPROBE"))
	return n
}

// StartProbe reproduces "open many chats" deterministically. After a start
// delay (WHATS_GTK_MEMPROBE_DELAY seconds, default 30) it opens every chat in
// chats, one every probeInterval, for the given number of rounds. Each round
// ends on the same chat, so the snapshot taken after each round is
// comparable: growth that tends to zero is caches warming up; a steady
// per-round growth is a leak, and the per-type deltas say what leaks.
//
// listChats is called once on a background goroutine; open is called on the
// GTK main loop.
func StartProbe(rounds int, listChats func() []string, open func(jid string)) {
	if rounds <= 0 {
		return
	}
	delay := probeDefaultDelay
	if v, err := strconv.Atoi(os.Getenv("WHATS_GTK_MEMPROBE_DELAY")); err == nil && v >= 0 {
		delay = time.Duration(v) * time.Second
	}
	log.Printf("[MemDiag] probe: %d rounds starting in %s", rounds, delay)

	go func() {
		time.Sleep(delay)
		chats := listChats()
		if len(chats) < 2 {
			log.Printf("[MemDiag] probe: need at least 2 chats, got %d", len(chats))
			return
		}
		stateMu.Lock()
		probing = true
		stateMu.Unlock()
		defer func() {
			stateMu.Lock()
			probing = false
			stateMu.Unlock()
		}()

		openAndWait := func(jid string) {
			glib.IdleAdd(func() { open(jid) })
			time.Sleep(probeInterval)
		}

		endChat := chats[len(chats)-1]
		openAndWait(endChat)
		snaps := []*memstat.Snapshot{settle("probe round 0 (baseline)")}
		log.Printf("[MemDiag] probe: baseline RSS %dMB, cycling %d chats", snaps[0].Rss["total"]/1024, len(chats))

		for r := 1; r <= rounds; r++ {
			for _, jid := range chats {
				openAndWait(jid)
			}
			s := settle(fmt.Sprintf("probe round %d", r))
			log.Printf("[MemDiag] probe %s", memstat.SummaryLine(snaps[len(snaps)-1], s))
			snaps = append(snaps, s)
		}

		// Drain: keep reclaiming on the final state. If the live counts keep
		// dropping, gotk4 just needs more GC cycles than one reclaim gives
		// (it frees nested objects one level per couple of cycles); if they
		// stay put, the objects are really retained.
		for i := 1; i <= probeDrainPasses; i++ {
			time.Sleep(time.Second)
			s := settle(fmt.Sprintf("probe drain %d", i))
			log.Printf("[MemDiag] probe drain %d: RSS %dMB, rows %d, bubble boxes %d, go bubbles %d, thumbs %d",
				i, s.Rss["total"]/1024, s.Gauges["live.gobj.message_row"], s.Gauges["live.gobj.bubble_box"],
				s.Gauges["live.go.bubble"], s.Gauges["live.gobj.texture.thumb"])
			snaps = append(snaps, s)
		}

		path := filepath.Join(dir, "probe-report.txt")
		if err := os.WriteFile(path, probeReport(chats, snaps), 0o644); err != nil {
			log.Printf("[MemDiag] probe: writing report failed: %v", err)
			return
		}
		log.Printf("[MemDiag] probe finished; report written to %s", path)
	}()
}

func probeReport(chats []string, snaps []*memstat.Snapshot) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "memprobe: %d rounds over %d chats, %s between switches\n", len(snaps)-1, len(chats), probeInterval)
	fmt.Fprintf(&b, "chats: %v\n\n", chats)
	b.WriteString("Every row is measured on the same chat after a GC + malloc_trim.\n")
	b.WriteString("A Δ that shrinks toward 0 is caches warming up; a steady Δ per round is a leak.\n\n")

	fmt.Fprintf(&b, "%-5s %8s %7s %7s %7s %7s %7s %10s %8s %7s %6s %4s\n",
		"round", "RSS MB", "ΔRSS", "heap", "anon", "gpu", "memfd", "mallocFree", "GObjs", "ΔGObj", "gorout", "Δ")
	for i, s := range snaps {
		dRss, dObj, dG := int64(0), int64(0), 0
		if i > 0 {
			p := snaps[i-1]
			dRss = s.Rss["total"] - p.Rss["total"]
			dObj = total(s.GObjects) - total(p.GObjects)
			dG = s.Goroutines - p.Goroutines
		}
		fmt.Fprintf(&b, "%-5d %8.1f %+7.1f %7.1f %7.1f %7.1f %7.1f %10.1f %8d %+7d %6d %+4d\n",
			i, mib(s.Rss["total"]), mib(dRss), mib(s.Rss["heap"]), mib(s.Rss["anon"]), mib(s.Rss["gpu"]),
			mib(s.Rss["memfd"]), float64(s.Malloc.Free)/(1<<20), total(s.GObjects), dObj, s.Goroutines, dG)
	}

	// Round 1 vs last excludes the first-round warm-up (caches filling).
	from := snaps[0]
	if len(snaps) > 2 {
		from = snaps[1]
	}
	b.WriteString("\n\n")
	memstat.WriteReport(&b, from, snaps[len(snaps)-1])
	return b.Bytes()
}

func mib(kib int64) float64 { return float64(kib) / 1024 }

func total(m map[string]int) int64 {
	var s int64
	for _, v := range m {
		s += int64(v)
	}
	return s
}
