package flac

import (
	"encoding/hex"
	"testing"
)

func TestFrameLength(t *testing.T) {
	t.Parallel()
	const streamRate = 44100
	for _, tc := range []struct {
		name, header  string
		addCRC        bool // header has none
		samples, rate int
	}{
		// From the reference encoder.
		{"common size and rate", "fff8ca88009e", false, 4096, 48000},
		{"16-bit size, rate in Hz", "fff87d080003e7303921", false, 1000, 12345},
		{"size 192, rate in kHz", "fff81c0800259a", false, 192, 37000},
		{"16-bit size, rate in tens of Hz", "fff87e0800012b12bf03", false, 300, 47990},

		{"coded number of 7 bytes, 8-bit size", "fff96a08fe8080808080807f", true, 128, 48000},
		{"rate in STREAMINFO", "fff8508800", true, 4608, streamRate},

		{"wrong CRC", "fff8ca88009f", false, 0, 0},
		{"cut before the CRC", "fff8ca8800", false, 0, 0},
		{"cut within the stored rate", "fff87d080003e730", false, 0, 0},
		{"reserved size", "fff80a8800", true, 0, 0},
		{"forbidden rate", "fff8cf8800", true, 0, 0},
		{"size 65536", "fff87a8800ffff", true, 0, 0},
		{"stored rate of 0", "fff8cd88000000", true, 0, 0},
		{"coded number starts with a continuation byte", "fff8ca8880", true, 0, 0},
		{"coded number starts with 0xff", "fff8ca88ffffffffffffffff", true, 0, 0},
		{"no sync code", "fff0ca8800", true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			header, err := hex.DecodeString(tc.header)
			if err != nil {
				t.Fatal(err)
			}
			if tc.addCRC {
				header = append(header, crc8(header))
			}
			if samples, rate := FrameLength(header, streamRate); samples != tc.samples || rate != tc.rate {
				t.Errorf("FrameLength(%x) = %d, %d, want %d, %d", header, samples, rate, tc.samples, tc.rate)
			}
		})
	}
}

// The codes that stand for a value of their own, from the tables in RFC 9639
// sections 9.1.1 and 9.1.2.
func TestFrameLengthCodes(t *testing.T) {
	t.Parallel()
	sizes := map[byte]int{
		1: 192, 2: 576, 3: 1152, 4: 2304, 5: 4608,
		8: 256, 9: 512, 10: 1024, 11: 2048, 12: 4096, 13: 8192, 14: 16384, 15: 32768,
	}
	rates := map[byte]int{
		1: 88200, 2: 176400, 3: 192000, 4: 8000, 5: 16000, 6: 22050,
		7: 24000, 8: 32000, 9: 44100, 10: 48000, 11: 96000,
	}
	for size, wantSamples := range sizes {
		for rate, wantRate := range rates {
			header := []byte{0xff, 0xf8, size<<4 | rate, 0x08, 0x00}
			samples, got := FrameLength(append(header, crc8(header)), 0)
			if samples != wantSamples || got != wantRate {
				t.Errorf("codes %d and %d = %d, %d, want %d, %d", size, rate, samples, got, wantSamples, wantRate)
			}
		}
	}
}

func TestStreamInfoRate(t *testing.T) {
	t.Parallel()
	info := make([]byte, 34)
	copy(info[10:], []byte{0x0a, 0xc4, 0x42}) // 44100 Hz, stereo
	if got := StreamInfoRate(info); got != 44100 {
		t.Errorf("rate = %d, want 44100", got)
	}
	if got := StreamInfoRate(info[:33]); got != 0 {
		t.Errorf("rate of a short block = %d, want 0", got)
	}
}

func FuzzFrameLength(f *testing.F) {
	for _, s := range []string{"", "fff8ca88009e", "fff87d080003e7303921", "fff81c0800259a", "fff87e0800012b12bf03"} {
		frame, err := hex.DecodeString(s)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(frame)
	}
	f.Fuzz(func(t *testing.T, frame []byte) {
		samples, rate := FrameLength(frame, 0)
		if samples < 0 || samples > maxBlockSize || rate < 0 || rate > 655350 || samples == 0 && rate != 0 {
			t.Errorf("FrameLength = %d, %d", samples, rate)
		}
	})
}
