package aspeed

import "math"

// This file derives from upstream ipmi-connect's internal/ami/video_policy.go by Anton Musin
// (MPL-2.0), which was checked against AMI's reference decoder and a Lenovo ThinkServer RD450X.

// MegaRACConfig decodes the stream the way AMI's own viewer does on boards with a dedicated KVM
// port: signed quantisers, limited-range (16 to 235) colour and a palette reset on every frame.
func MegaRACConfig() Config {
	return Config{
		Quantizer:       signedQuantizer,
		Color:           limitedRangeColor,
		ResetPalette:    true,
		ClearOnResize:   true,
		BlackBackground: true,
	}
}

// signedQuantizer reproduces reading the original quantiser as a signed byte and clamping negative
// values to one. The table is already scaled and truncated.
func signedQuantizer(table [64]int32, sel byte, chroma bool) [64]int32 {
	var aan [8]float64
	for i := range aan {
		aan[i] = math.Sqrt2 * math.Cos(float64(i)*math.Pi/16)
	}
	aan[0], aan[4] = 1, 1
	for i, value := range table {
		scale := aan[i/8] * aan[i%8]
		if value>>16 < int32(128*scale) {
			continue
		}
		// Truncation puts these positive luma values in the same bucket as 128.
		if !chroma && sel == 0 && (i == 61 || i == 63) {
			continue
		}
		table[i] = int32(scale) << 16
	}
	return table
}

func limitedRangeColor(y, cb, cr float64) [4]byte {
	y = math.Round(1.164 * (y - 16))
	cb, cr = cb-128, cr-128
	return [4]byte{
		clampByte(y + math.Floor(1.597656*cr+0.5)),
		clampByte(y + math.Floor(-0.390625*cb+0.5) + math.Floor(-0.8125*cr+0.5)),
		clampByte(y + math.Floor(2.015625*cb+0.5)),
		0xff,
	}
}
