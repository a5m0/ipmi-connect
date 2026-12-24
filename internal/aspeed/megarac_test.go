package aspeed

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func words(w ...uint32) []byte {
	var b []byte
	for _, v := range w {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

// vqTile is one tile of palette colour 0 (Y 0x90, neutral chroma), then the end of the frame.
var vqTile = words(0x59210101, 0x20000000, 0)

// The digests are of AMI's reference decoder's output, recorded by upstream's Anton Musin.
func TestMegaRACConfigMatchesAMIReference(t *testing.T) {
	for _, c := range []struct {
		name string
		h    Header
		data []byte
		want string
	}{
		// Zero DC, and one Cb coefficient whose unsigned quantiser is above 127.
		{"signed quantiser", Header{Width: 8, Height: 8}, words(0x028ffe7f, 0x81200000, 0),
			"2eec7441c8fb26ee29eb38e8f4de4eb283599817e0b40c17acd080cdddb40640"},
		{"4:2:0", Header{Width: 16, Height: 16, Mode420: 1}, vqTile,
			"1a0d83c0e7408f11e885358e756aeb85541ad4f05391be85be8191279f137e06"},
	} {
		d := NewDecoderWithConfig(MegaRACConfig())
		if err := d.Decode(c.h, c.data); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := digest(d.Frame()); got != c.want {
			t.Errorf("%s: digest %s, want %s", c.name, got, c.want)
		}
	}
}

func TestSignedQuantizersMatchAMIReference(t *testing.T) {
	const want = "7d95cd57689ca9ecbffe173db5c19476442a7f1a4ca8d2b067645d2bd70dd842"
	var tables []byte
	for plane := range 2 {
		for sel := range byte(8) {
			d := NewDecoderWithConfig(MegaRACConfig())
			if err := d.Decode(Header{Width: 8, Height: 8, LumaSelector: sel, ChromaSelector: sel, AdvanceSelector: sel}, make([]byte, 8)); err != nil {
				t.Fatal(err)
			}
			if d.qt[plane] != d.qt[plane+2] {
				t.Errorf("selector %d plane %d differs between passes", sel, plane)
			}
			for _, q := range d.qt[plane] {
				tables = binary.LittleEndian.AppendUint32(tables, uint32(q))
			}
		}
	}
	if got := digest(tables); got != want {
		t.Errorf("quantisers %s, want %s", got, want)
	}
}

func TestChromaUsesLumaTables(t *testing.T) {
	d := NewDecoder()
	h := Header{Width: 8, Height: 8, LumaSelector: 4, ChromaSelector: 4, AdvanceSelector: 7}
	for _, on := range []bool{false, true, false} { // the change alone must rebuild the tables
		h.ChromaUsesLuma = on
		if err := d.Decode(h, make([]byte, 8)); err != nil {
			t.Fatal(err)
		}
		if same := d.qt[1] == d.qt[0] && d.qt[3] == d.qt[2]; same != on {
			t.Errorf("ChromaUsesLuma %v: chroma tables equal the luma ones: %v", on, same)
		}
	}
}

// A 4:2:0 block that sticks out over the right edge must not run on into the next row.
func TestMode420ClipsAtTheRightEdge(t *testing.T) {
	d := NewDecoder()
	if err := d.Decode(Header{Width: 24, Height: 16, Mode420: 1}, words(0xd0100921, 0x01012000, 0)); err != nil {
		t.Fatal(err)
	}
	white := []byte{0xff, 0xff, 0xff, 0xff}
	painted := 0
	for y := range 16 {
		for x := range 24 {
			if px := d.Frame()[(y*24+x)*4:][:4]; !bytes.Equal(px, white) {
				painted++
				if x < 16 {
					t.Fatalf("the block at x=16 painted (%d,%d)", x, y)
				}
			}
		}
	}
	if painted != 8*16 {
		t.Errorf("painted %d pixels, want the visible half of the block (128)", painted)
	}
}
