// Package webpinfo reads metadata from WebP containers without decoding them.
// It is pure Go (no GTK) so it can be unit-tested cheaply.
package webpinfo

import "encoding/binary"

// FrameCount returns the number of animation frames (ANMF chunks) in a WebP
// file. It returns 0 for data that is not a WebP container or has no
// animation frames (a still image).
func FrameCount(data []byte) int {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0
	}

	end := len(data)
	if riffSize := int(binary.LittleEndian.Uint32(data[4:8])) + 8; riffSize >= 12 && riffSize < end {
		end = riffSize
	}

	frames := 0
	for off := 12; off+8 <= end; {
		fourCC := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if size < 0 || size > end-off-8 {
			break // truncated or corrupt chunk
		}
		if fourCC == "ANMF" {
			frames++
		}
		// Chunks are padded to an even size.
		off += 8 + size + size&1
	}
	return frames
}
