package logger

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"whats-gtk/internal/memreclaim"
)

// TextureSource categorizes texture allocations by their origin.
type TextureSource int

const (
	TextureSourceUnknown TextureSource = iota
	TextureSourceAvatar
	TextureSourceImage
	TextureSourceStickerFrame
	TextureSourceStickerPreview
	TextureSourceThumbnail
	TextureSourceVideo
	TextureSourceCall
)

var textureSourceNames = []string{
	"unknown",
	"avatar",
	"image",
	"sticker_frame",
	"sticker_preview",
	"thumbnail",
	"video",
	"call",
}

func (s TextureSource) String() string {
	if int(s) < len(textureSourceNames) {
		return textureSourceNames[s]
	}
	return "unknown"
}

// TextureStats tracks allocations per source.
type TextureStats struct {
	mu       sync.Mutex
	count    map[TextureSource]int64
	bytes    map[TextureSource]int64
	active   map[TextureSource]int64 // currently held
	released map[TextureSource]int64
}

var globalTextureStats = &TextureStats{
	count:    make(map[TextureSource]int64),
	bytes:    make(map[TextureSource]int64),
	active:   make(map[TextureSource]int64),
	released: make(map[TextureSource]int64),
}

// TrackTextureAllocation records a new texture allocation.
func TrackTextureAllocation(source TextureSource, width, height int) {
	// Each pixel is 4 bytes (RGBA)
	bytes := int64(width * height * 4)
	globalTextureStats.mu.Lock()
	globalTextureStats.count[source]++
	globalTextureStats.bytes[source] += bytes
	globalTextureStats.active[source]++
	globalTextureStats.mu.Unlock()

	// Texture pixels live in C memory that Go's GC cannot see; report them
	// so the GC runs (and frees released textures) under native pressure.
	memreclaim.NoteNativeAlloc(bytes)
}

// TrackTextureRelease records a texture being released.
func TrackTextureRelease(source TextureSource, width, height int) {
	globalTextureStats.mu.Lock()
	if globalTextureStats.active[source] > 0 {
		globalTextureStats.active[source]--
	}
	globalTextureStats.released[source]++
	globalTextureStats.mu.Unlock()
}

// GetTextureStats returns a snapshot of texture statistics.
func GetTextureStats() map[string]TextureStat {
	globalTextureStats.mu.Lock()
	defer globalTextureStats.mu.Unlock()

	result := make(map[string]TextureStat)
	for src := TextureSourceAvatar; src <= TextureSourceCall; src++ {
		name := src.String()
		result[name] = TextureStat{
			TotalAllocated:  globalTextureStats.count[src],
			TotalBytes:      globalTextureStats.bytes[src],
			CurrentlyActive: globalTextureStats.active[src],
			TotalReleased:   globalTextureStats.released[src],
		}
	}
	return result
}

// TextureStat represents stats for one texture source.
type TextureStat struct {
	TotalAllocated  int64
	TotalBytes      int64
	CurrentlyActive int64
	TotalReleased   int64
}

// AnimationStats tracks active sticker animations.
var (
	animationStatsMu   sync.Mutex
	activeAnimations   int64
	totalAnimations    int64
	animationFrames    int64
	maxConcurrentAnims int64
)

// TrackAnimationStart records a new animation being loaded.
func TrackAnimationStart(frameCount int) {
	animationStatsMu.Lock()
	activeAnimations++
	totalAnimations++
	animationFrames += int64(frameCount)
	if activeAnimations > maxConcurrentAnims {
		maxConcurrentAnims = activeAnimations
	}
	animationStatsMu.Unlock()
}

// TrackAnimationStop records an animation being unloaded.
func TrackAnimationStop(frameCount int) {
	animationStatsMu.Lock()
	if activeAnimations > 0 {
		activeAnimations--
	}
	animationFrames -= int64(frameCount)
	animationStatsMu.Unlock()
}

// GetAnimationStats returns animation statistics.
func GetAnimationStats() (active, total, frames, maxConcurrent int64) {
	animationStatsMu.Lock()
	defer animationStatsMu.Unlock()
	return activeAnimations, totalAnimations, animationFrames, maxConcurrentAnims
}

// RSSInfo contains memory info from /proc/self/status.
type RSSInfo struct {
	VmRSS       int64 // KB
	RssAnon     int64 // KB
	RssFile     int64 // KB
	RssShmem    int64 // KB
	GoHeapAlloc int64 // bytes
	GoHeapSys   int64 // bytes
	GoStackSys  int64 // bytes
}

// ReadRSS reads memory info from /proc/self/status.
func ReadRSS() RSSInfo {
	info := RSSInfo{}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return info
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "VmRSS:") {
			info.VmRSS = parseKb(line)
		} else if strings.HasPrefix(line, "RssAnon:") {
			info.RssAnon = parseKb(line)
		} else if strings.HasPrefix(line, "RssFile:") {
			info.RssFile = parseKb(line)
		} else if strings.HasPrefix(line, "RssShmem:") {
			info.RssShmem = parseKb(line)
		}
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	info.GoHeapAlloc = int64(m.Alloc)
	info.GoHeapSys = int64(m.Sys)
	info.GoStackSys = int64(m.StackSys)

	return info
}

func parseKb(line string) int64 {
	parts := strings.Fields(line)
	if len(parts) >= 2 {
		val, _ := strconv.ParseInt(parts[1], 10, 64)
		return val
	}
	return 0
}

// StartEnhancedMemoryMonitor starts the enhanced memory monitor.
func StartEnhancedMemoryMonitor(rb *RingBuffer) {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			logEnhancedMemoryStats(rb)
		}
	}()
}

func logEnhancedMemoryStats(rb *RingBuffer) {
	rss := ReadRSS()

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	allocMB := float64(m.Alloc) / 1024 / 1024
	sysMB := float64(m.Sys) / 1024 / 1024
	goroutines := runtime.NumGoroutine()

	// Texture stats
	texStats := GetTextureStats()
	var texSummary strings.Builder
	texSummary.WriteString(" | Textures: ")
	first := true
	for name, stat := range texStats {
		if stat.CurrentlyActive > 0 || stat.TotalAllocated > 0 {
			if !first {
				texSummary.WriteString(", ")
			}
			first = false
			texSummary.WriteString(fmt.Sprintf("%s(active=%d,total=%d,%.1fMB)",
				name, stat.CurrentlyActive, stat.TotalAllocated,
				float64(stat.TotalBytes)/1024/1024))
		}
	}

	// Animation stats
	activeAnim, totalAnim, animFrames, maxConcurrent := GetAnimationStats()

	msg := fmt.Sprintf("[Diagnóstico/Memória] Alloc: %.1f MB | Sys: %.1f MB | RSS: %d MB | Goroutines: %d | NumGC: %d | Animations(active=%d,total=%d,frames=%d,max=%d)%s",
		allocMB, sysMB, rss.VmRSS/1024, goroutines, m.NumGC,
		activeAnim, totalAnim, animFrames, maxConcurrent, texSummary.String())
	log.Println(msg)

	// Also log to ring buffer
	rb.Append(msg)
}

// ForceGC schedules a collection that finalizes released GTK objects and
// returns freed memory to the OS.
func ForceGC() {
	memreclaim.Reclaim()
}

// SetGCPercent sets the GC target percentage.
func SetGCPercent(percent int) int {
	return debug.SetGCPercent(percent)
}
