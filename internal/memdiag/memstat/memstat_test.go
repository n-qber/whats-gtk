package memstat

import (
	"strings"
	"testing"
)

const sampleSmaps = `5c0212075000-5c021208b000 r--p 00000000 08:02 414124                     /usr/bin/whats-gtk
Size:                 88 kB
Rss:                  80 kB
Anonymous:             0 kB
5c0213000000-5c0214000000 rw-p 00000000 00:00 0                          [heap]
Size:              16384 kB
Rss:               10000 kB
7f0000000000-7f0001000000 rw-p 00000000 00:00 0
Rss:                2048 kB
7f0002000000-7f0003000000 rw-s 1000 00:0d 123                            /dev/dri/renderD128
Rss:                 512 kB
7f0004000000-7f0005000000 rw-s 0 00:01 9                                 /memfd:gdk-wayland (deleted)
Rss:                 256 kB
7ffd00000000-7ffd00021000 rw-p 00000000 00:00 0                          [stack]
Rss:                  64 kB
VmFlags: rd wr mr mw me gd ac
`

func TestParseSmaps(t *testing.T) {
	got, err := ParseSmaps(strings.NewReader(sampleSmaps))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"file": 80, "heap": 10000, "anon": 2048, "gpu": 512, "memfd": 256, "stack": 64,
		"total": 80 + 10000 + 2048 + 512 + 256 + 64}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %d, want %d", k, got[k], v)
		}
	}
}

const sampleDump = `goroutine 1 [running]:
main.main()
	/src/main.go:10 +0x1d

goroutine 7 [chan receive]:
runtime.gopark(0x0?, 0x0?, 0x0?, 0x0?, 0x0?)
	/go/src/runtime/proc.go:424 +0xce
whats-gtk/internal/bridge.(*MediaService).worker(0xc000123000)
	/src/internal/bridge/media.go:120 +0x45
created by whats-gtk/internal/bridge.NewMediaService in goroutine 1
	/src/internal/bridge/media.go:80 +0x1a5

goroutine 8 [chan receive]:
whats-gtk/internal/bridge.(*MediaService).worker(0xc000123000)
	/src/internal/bridge/media.go:120 +0x45
created by whats-gtk/internal/bridge.NewMediaService in goroutine 1
	/src/internal/bridge/media.go:80 +0x1a5
`

func TestGroupGoroutines(t *testing.T) {
	got := GroupGoroutines([]byte(sampleDump))
	key := "whats-gtk/internal/bridge.(*MediaService).worker <- whats-gtk/internal/bridge.NewMediaService (bridge/media.go:80)"
	if got[key] != 2 {
		t.Errorf("worker group = %d, want 2; groups: %v", got[key], got)
	}
	if got["main.main <- ?"] != 1 {
		t.Errorf("main group missing; groups: %v", got)
	}
}

func TestTopDeltas(t *testing.T) {
	prev := map[string]int{"a": 10, "b": 5, "c": 1}
	cur := map[string]int{"a": 11, "b": 50, "d": 3}
	ds := TopDeltas(prev, cur, 2)
	if len(ds) != 2 || ds[0].Name != "b" || ds[0].Diff != 45 || ds[1].Name != "d" {
		t.Errorf("TopDeltas = %+v", ds)
	}
}
