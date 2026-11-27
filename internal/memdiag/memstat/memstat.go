// Package memstat holds the pure-Go parts of the memory diagnostics: parsing
// /proc/self/smaps and goroutine dumps, and diffing snapshots. It has no cgo
// or GTK dependency so it can be unit-tested cheaply.
package memstat

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Malloc is glibc's view of the native heap (mallinfo2), in bytes.
type Malloc struct {
	InUse int64 // uordblks + hblkhd: allocated and not freed
	Free  int64 // fordblks: freed but still held by malloc (not returned to the OS)
	Mmap  int64 // hblkhd: large allocations served by mmap
}

// Snapshot is one measurement of every layer memory can live in.
type Snapshot struct {
	Seq   int
	Time  time.Time
	Label string

	// Rss is resident memory in KiB per smaps category (see Category), plus
	// "total".
	Rss    map[string]int64
	Malloc Malloc

	GoHeapInuse uint64
	GoSys       uint64
	NumGC       uint32
	Goroutines  int

	// GoroutineGroups counts goroutines per creation site / blocking point.
	GoroutineGroups map[string]int
	// GObjects counts live instances per GType name (needs
	// GOBJECT_DEBUG=instance-count, otherwise empty).
	GObjects map[string]int
	// Gauges are app-registered sizes (caches, maps, rows).
	Gauges map[string]int
}

// Category classifies one smaps mapping by its pathname.
func Category(path string) string {
	switch {
	case path == "":
		return "anon"
	case path == "[heap]":
		return "heap"
	case strings.HasPrefix(path, "[stack"):
		return "stack"
	case strings.HasPrefix(path, "/dev/dri"), strings.Contains(path, "drm"),
		strings.HasPrefix(path, "/dmabuf"), strings.HasPrefix(path, "anon_inode:dmabuf"),
		strings.HasPrefix(path, "/i915"), strings.HasPrefix(path, "/SYSV"):
		return "gpu"
	case strings.HasPrefix(path, "/memfd:"):
		return "memfd"
	case strings.HasPrefix(path, "/"):
		return "file"
	default:
		return "other"
	}
}

// ParseSmaps sums Rss (KiB) per Category from /proc/<pid>/smaps content.
func ParseSmaps(r io.Reader) (map[string]int64, error) {
	out := map[string]int64{}
	cat := "other"
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if isMappingHeader(fields[0]) {
			path := ""
			if len(fields) >= 6 {
				path = strings.Join(fields[5:], " ")
			}
			cat = Category(path)
			continue
		}
		if fields[0] == "Rss:" && len(fields) >= 2 {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err == nil {
				out[cat] += kb
				out["total"] += kb
			}
		}
	}
	return out, sc.Err()
}

// isMappingHeader reports whether s looks like "start-end" in hex.
func isMappingHeader(s string) bool {
	dash := strings.IndexByte(s, '-')
	if dash <= 0 || dash == len(s)-1 {
		return false
	}
	for _, part := range []string{s[:dash], s[dash+1:]} {
		if _, err := strconv.ParseUint(part, 16, 64); err != nil {
			return false
		}
	}
	return true
}

// GroupGoroutines parses a full goroutine dump (runtime.Stack(buf, true), or
// pprof goroutine debug=2) and counts goroutines per
// "blocked-at <- created-by" key. Runtime-internal frames are skipped so the
// key points at app or library code.
func GroupGoroutines(dump []byte) map[string]int {
	out := map[string]int{}
	for _, block := range bytes.Split(dump, []byte("\n\n")) {
		lines := strings.Split(strings.TrimSpace(string(block)), "\n")
		if len(lines) < 2 || !strings.HasPrefix(lines[0], "goroutine ") {
			continue
		}
		blocked, created := "", "?"
		for i := 1; i < len(lines); i++ {
			l := lines[i]
			if strings.HasPrefix(l, "\t") {
				continue
			}
			if strings.HasPrefix(l, "created by ") {
				created = strings.TrimPrefix(l, "created by ")
				if j := strings.Index(created, " in goroutine "); j >= 0 {
					created = created[:j]
				}
				if i+1 < len(lines) {
					created += " (" + fileLine(lines[i+1]) + ")"
				}
				break
			}
			if blocked == "" && !isRuntimeFrame(l) {
				blocked = funcName(l)
			}
		}
		if blocked == "" {
			blocked = funcName(lines[1])
		}
		out[blocked+" <- "+created]++
	}
	return out
}

func isRuntimeFrame(l string) bool {
	for _, p := range []string{"runtime.", "internal/", "sync.", "syscall.", "time.Sleep", "os/signal.", "net.(*", "internal/poll."} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

// funcName trims the argument list from a stack frame line.
func funcName(l string) string {
	if i := strings.LastIndex(l, "("); i > 0 {
		return l[:i]
	}
	return l
}

// fileLine trims the "+0x.." offset from a "\tfile:line +0x.." line and
// shortens the path to its last two elements.
func fileLine(l string) string {
	l = strings.TrimSpace(l)
	if i := strings.Index(l, " +0x"); i >= 0 {
		l = l[:i]
	}
	parts := strings.Split(l, "/")
	if len(parts) > 2 {
		l = strings.Join(parts[len(parts)-2:], "/")
	}
	return l
}

// Delta is the change of one named counter between two snapshots.
type Delta struct {
	Name string
	Prev int64
	Cur  int64
	Diff int64
}

// TopDeltas returns the n entries with the largest absolute change, skipping
// unchanged ones.
func TopDeltas[T int | int64](prev, cur map[string]T, n int) []Delta {
	var out []Delta
	seen := map[string]bool{}
	add := func(k string) {
		if seen[k] {
			return
		}
		seen[k] = true
		p, c := int64(prev[k]), int64(cur[k])
		if p != c {
			out = append(out, Delta{Name: k, Prev: p, Cur: c, Diff: c - p})
		}
	}
	for k := range cur {
		add(k)
	}
	for k := range prev {
		add(k)
	}
	sort.Slice(out, func(i, j int) bool {
		ai, aj := abs(out[i].Diff), abs(out[j].Diff)
		if ai != aj {
			return ai > aj
		}
		return out[i].Name < out[j].Name
	})
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func sum[T int | int64](m map[string]T) int64 {
	var s int64
	for _, v := range m {
		s += int64(v)
	}
	return s
}

func mb(kib int64) string { return fmt.Sprintf("%+.1f", float64(kib)/1024) }

func formatDeltas(ds []Delta) string {
	parts := make([]string, len(ds))
	for i, d := range ds {
		parts[i] = fmt.Sprintf("%s %+d", d.Name, d.Diff)
	}
	return strings.Join(parts, ", ")
}

// SummaryLine is a one-line diff between two snapshots, meant for the log.
func SummaryLine(prev, cur *Snapshot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s | RSS %dMB (%sMB: heap %s, anon %s, gpu %s, memfd %s, file %s)",
		cur.Seq, cur.Label, cur.Rss["total"]/1024, mb(cur.Rss["total"]-prev.Rss["total"]),
		mb(cur.Rss["heap"]-prev.Rss["heap"]), mb(cur.Rss["anon"]-prev.Rss["anon"]),
		mb(cur.Rss["gpu"]-prev.Rss["gpu"]), mb(cur.Rss["memfd"]-prev.Rss["memfd"]),
		mb(cur.Rss["file"]-prev.Rss["file"]))
	fmt.Fprintf(&b, " | malloc inuse %sMB free-retained %sMB",
		mb((cur.Malloc.InUse-prev.Malloc.InUse)/1024), mb((cur.Malloc.Free-prev.Malloc.Free)/1024))
	if len(cur.GObjects) > 0 {
		fmt.Fprintf(&b, " | GObj %d (%+d: %s)", sum(cur.GObjects), sum(cur.GObjects)-sum(prev.GObjects),
			formatDeltas(TopDeltas(prev.GObjects, cur.GObjects, 8)))
	}
	fmt.Fprintf(&b, " | goroutines %d (%+d", cur.Goroutines, cur.Goroutines-prev.Goroutines)
	if ds := TopDeltas(prev.GoroutineGroups, cur.GoroutineGroups, 3); len(ds) > 0 {
		b.WriteString(": " + formatDeltas(ds))
	}
	b.WriteString(")")
	if ds := TopDeltas(prev.Gauges, cur.Gauges, 6); len(ds) > 0 {
		b.WriteString(" | gauges " + formatDeltas(ds))
	}
	return b.String()
}

// WriteReport writes every layer of cur in full, followed by its diff
// against base.
func WriteReport(w io.Writer, base, cur *Snapshot) {
	fmt.Fprintf(w, "== snapshot #%d %s at %s ==\n\n", cur.Seq, cur.Label, cur.Time.Format(time.RFC3339))

	fmt.Fprintln(w, "-- RSS by mapping (MiB) --")
	writeSorted(w, cur.Rss, func(v int64) string { return fmt.Sprintf("%.1f", float64(v)/1024) })

	fmt.Fprintf(w, "\n-- glibc malloc (MiB) --\nin use %.1f | free but retained %.1f | mmap %.1f\n",
		float64(cur.Malloc.InUse)/(1<<20), float64(cur.Malloc.Free)/(1<<20), float64(cur.Malloc.Mmap)/(1<<20))

	fmt.Fprintf(w, "\n-- Go --\nheap in use %.1f MiB | sys %.1f MiB | NumGC %d | goroutines %d\n",
		float64(cur.GoHeapInuse)/(1<<20), float64(cur.GoSys)/(1<<20), cur.NumGC, cur.Goroutines)

	fmt.Fprintln(w, "\n-- app gauges --")
	writeSorted(w, cur.Gauges, func(v int) string { return strconv.Itoa(v) })

	fmt.Fprintf(w, "\n-- live GObjects by type (%d total) --\n", sum(cur.GObjects))
	if len(cur.GObjects) == 0 {
		fmt.Fprintln(w, "(none: needs GOBJECT_DEBUG=instance-count and a GLib built with debug; see live.gobj.* gauges)")
	}
	writeSorted(w, cur.GObjects, func(v int) string { return strconv.Itoa(v) })

	fmt.Fprintln(w, "\n-- goroutines by site (blocked at <- created by) --")
	writeSorted(w, cur.GoroutineGroups, func(v int) string { return strconv.Itoa(v) })

	if base != nil && base != cur {
		fmt.Fprintf(w, "\n== diff vs #%d %s (%s ago) ==\n", base.Seq, base.Label, cur.Time.Sub(base.Time).Round(time.Second))
		fmt.Fprintln(w, SummaryLine(base, cur))
		fmt.Fprintln(w, "\n-- RSS (KiB) --")
		writeDeltas(w, TopDeltas(base.Rss, cur.Rss, 0))
		fmt.Fprintln(w, "\n-- GObjects --")
		writeDeltas(w, TopDeltas(base.GObjects, cur.GObjects, 40))
		fmt.Fprintln(w, "\n-- goroutines --")
		writeDeltas(w, TopDeltas(base.GoroutineGroups, cur.GoroutineGroups, 20))
		fmt.Fprintln(w, "\n-- gauges --")
		writeDeltas(w, TopDeltas(base.Gauges, cur.Gauges, 0))
	}
}

func writeSorted[T int | int64](w io.Writer, m map[string]T, format func(T) string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		fmt.Fprintf(w, "%10s  %s\n", format(m[k]), k)
	}
}

func writeDeltas(w io.Writer, ds []Delta) {
	if len(ds) == 0 {
		fmt.Fprintln(w, "(no change)")
	}
	for _, d := range ds {
		fmt.Fprintf(w, "%+10d  %s (%d -> %d)\n", d.Diff, d.Name, d.Prev, d.Cur)
	}
}
