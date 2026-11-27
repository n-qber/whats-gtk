package webpinfo

import (
	"encoding/binary"
	"testing"
)

func chunk(fourCC string, payload []byte) []byte {
	out := []byte(fourCC)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(payload)))
	out = append(out, payload...)
	if len(payload)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

func riff(chunks ...[]byte) []byte {
	var body []byte
	body = append(body, "WEBP"...)
	for _, c := range chunks {
		body = append(body, c...)
	}
	out := []byte("RIFF")
	out = binary.LittleEndian.AppendUint32(out, uint32(len(body)))
	return append(out, body...)
}

func TestFrameCount(t *testing.T) {
	animated := riff(
		chunk("VP8X", make([]byte, 10)),
		chunk("ANIM", make([]byte, 6)),
		chunk("ANMF", make([]byte, 17)), // odd size exercises padding
		chunk("ANMF", make([]byte, 20)),
		chunk("ANMF", make([]byte, 3)),
	)

	tests := []struct {
		name string
		data []byte
		want int
	}{
		{"animated", animated, 3},
		{"still lossy", riff(chunk("VP8 ", make([]byte, 30))), 0},
		{"still extended", riff(chunk("VP8X", make([]byte, 10)), chunk("VP8L", make([]byte, 9))), 0},
		{"empty", nil, 0},
		{"not webp", []byte("GIF89a............"), 0},
		{"truncated after two frames", animated[:len(animated)-6], 2},
		{"bogus chunk size", riff(chunk("ANMF", nil)[:4], []byte{0xff, 0xff, 0xff, 0x7f}), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FrameCount(tt.data); got != tt.want {
				t.Errorf("FrameCount() = %d, want %d", got, tt.want)
			}
		})
	}
}
