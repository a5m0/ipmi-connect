package supermicro

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/a5m0/ipmi-connect/internal/aspeed"
)

// atenASTRects wraps the frames of the Dell's recorded ASPEED stream the way ATEN firmware sends
// them in 0x57 rects, and returns them with the headers the decoder should see.
func atenASTRects(t *testing.T) ([]Rect, []aspeed.Header, [][]byte) {
	t.Helper()
	data, err := os.ReadFile("../aspeed/testdata/c6220-pattern-1024x768.bin")
	if err != nil {
		t.Fatal(err)
	}
	var rects []Rect
	var headers []aspeed.Header
	var streams [][]byte
	for len(data) > 0 {
		n := int(binary.BigEndian.Uint32(data))
		msg := data[4 : 4+n]
		data = data[4+n:]
		h := aspeed.Header{
			Mode420: msg[1], LumaSelector: msg[2], ChromaSelector: msg[3],
			Width: int(binary.BigEndian.Uint16(msg[8:10])), Height: int(binary.BigEndian.Uint16(msg[10:12])),
		}
		h.AdvanceSelector = h.LumaSelector
		// Literal wire bytes, not the decoder's constants, so a wrong constant fails the test.
		sub := [2]byte{0x01, 0xBC} // 444
		if h.Mode420 == 1 {
			sub = [2]byte{0x01, 0xA6} // 422
		}
		payload := append([]byte{h.LumaSelector, h.ChromaSelector, sub[0], sub[1]}, msg[12:]...)
		rects = append(rects, Rect{W: uint16(h.Width), H: uint16(h.Height), Encoding: encodingAST, Data: payload})
		headers = append(headers, h)
		streams = append(streams, msg[12:])
	}
	return rects, headers, streams
}

func TestSessionDecodesASPEEDRects(t *testing.T) {
	rects, headers, streams := atenASTRects(t)
	s := newSession(nil, nil, ServerInfo{Video: true, KeyboardMouse: true})
	sink := &recordingSink{}
	ref := aspeed.NewDecoder()
	for i, r := range rects {
		s.handleUpdate(FramebufferUpdate{Rects: []Rect{r}}, sink)
		if err := ref.Decode(headers[i], streams[i]); err != nil {
			t.Fatal(err)
		}
		if sink.w != headers[i].Width || sink.h != headers[i].Height {
			t.Fatalf("frame %d: screen %dx%d", i, sink.w, sink.h)
		}
		if !bytes.Equal(sink.pix, ref.Frame()) {
			t.Fatalf("frame %d differs from the ASPEED decoder's own output", i)
		}
	}
	if sink.frames != len(rects) {
		t.Errorf("%d screen updates for %d rects", sink.frames, len(rects))
	}
}

// The first recorded frame, sent as an ATEN rect, must decode to exactly what Aspeed's reference
// decoder produced for it.
func TestASPEEDRectMatchesTheReference(t *testing.T) {
	rects, _, _ := atenASTRects(t)
	golden, err := os.ReadFile("../aspeed/testdata/c6220-pattern-1024x768.golden")
	if err != nil {
		t.Fatal(err)
	}
	want, _, _ := strings.Cut(string(golden), "\n")
	s := newSession(nil, nil, ServerInfo{Video: true, KeyboardMouse: true})
	sink := &recordingSink{}
	s.handleUpdate(FramebufferUpdate{Rects: rects[:1]}, sink)
	if got := fmt.Sprintf("0 %dx%d %x", sink.w, sink.h, sha256.Sum256(sink.pix)); got != strings.TrimSpace(want) {
		t.Fatalf("frame differs from the reference:\n got  %s\n want %s", got, want)
	}
}

// Both subsampling codes as they appear on the wire. The recorded stream may use only one.
func TestASPEEDSubsamplingCodes(t *testing.T) {
	endOfFrame := []byte{0, 0, 0, 0x90, 0, 0, 0, 0} // a valid frame that paints no block
	tests := []struct {
		name string
		code [2]byte
		ok   bool
	}{
		{"444", [2]byte{0x01, 0xBC}, true},
		{"422", [2]byte{0x01, 0xA6}, true},
		{"420", [2]byte{0x01, 0xA4}, false},
		{"hexadecimal 0x0444", [2]byte{0x04, 0x44}, false},
		{"hexadecimal 0x0422", [2]byte{0x04, 0x22}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := append([]byte{4, 7, tt.code[0], tt.code[1]}, endOfFrame...)
			err := (&astVideo{}).decode(data, newFrame(16, 16))
			if tt.ok && err != nil {
				t.Fatalf("decode = %v, want no error", err)
			}
			if !tt.ok && (err == nil || !strings.Contains(err.Error(), "subsampling")) {
				t.Fatalf("decode = %v, want an unknown subsampling error", err)
			}
		})
	}
}

// ASPEED rects without data must not allocate a picture, as for Hermon.
func TestASPEEDEmptyRectsDoNotAllocate(t *testing.T) {
	s := newSession(nil, nil, ServerInfo{Video: true, KeyboardMouse: true})
	sink := &recordingSink{}
	s.handleUpdate(FramebufferUpdate{Rects: []Rect{{W: 1920, H: 1200, Encoding: encodingAST}}}, sink)
	if s.frame != nil || sink.frames != 0 {
		t.Fatalf("frame = %v after %d updates, want none for an empty rect", s.frame, sink.frames)
	}
}

func TestUnsupportedEncodingIsReported(t *testing.T) {
	s := newSession(nil, nil, ServerInfo{Video: true, KeyboardMouse: true})
	sink := &recordingSink{}
	s.handleUpdate(FramebufferUpdate{Rects: []Rect{{W: 800, H: 600, Encoding: 0x42, Data: []byte{1}}}}, sink)
	if len(sink.statuses) == 0 || !strings.Contains(sink.statuses[len(sink.statuses)-1], "0x42") {
		t.Errorf("statuses %q, want the unsupported encoding named", sink.statuses)
	}
}
