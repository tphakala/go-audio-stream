package asc

import (
	"encoding/hex"
	"testing"
)

func TestParse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config  string
		samples, rate int
	}{
		{"bits follow the config", "120856e500", 1024, 44100},
		{"implicit SBR names a second rate", "131056e598", 1024, 24000},
		{"explicit SBR", "2b118800", 1024, 24000},
		{"explicit SBR, short frames", "2b118a00", 960, 24000},
		{"explicit SBR and PS", "eb118800", 1024, 24000},
		{"low delay", "b99100", 512, 48000},
		{"low delay, short frames", "b994", 480, 48000},
		{"object type behind an escape", "f8e64000", 512, 48000},
		{"explicit rate", "17802ee008", 1024, 24000},
		{"explicit rate too high", "178186a008", 1024, 0},
		{"explicit rate too low", "1780003208", 1024, 0},
		{"reserved rate index", "1688", 1024, 0},
		{"unknown object type", "f9462000", 1024, 0},
		{"truncated", "12", 1024, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, err := hex.DecodeString(tc.config)
			if err != nil {
				t.Fatal(err)
			}
			if samples, rate := Parse(config); samples != tc.samples || rate != tc.rate {
				t.Errorf("Parse(%s) = %d, %d, want %d, %d", tc.config, samples, rate, tc.samples, tc.rate)
			}
		})
	}
}

// The object types with frames of 1024 or 960 samples.
func TestParseLongFrameTypes(t *testing.T) {
	t.Parallel()
	for _, objectType := range []int{1, 2, 3, 4, 6, 7, 17} {
		config := uint16(objectType<<11 | 6<<7 | 2<<3) // 24 kHz, stereo
		if samples, rate := Parse([]byte{byte(config >> 8), byte(config)}); samples != 1024 || rate != 24000 {
			t.Errorf("object type %d: Parse = %d, %d, want 1024, 24000", objectType, samples, rate)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"", "1210", "131056e598", "2b118a00", "f8e6412ee000", "17802ee008"} {
		config, err := hex.DecodeString(s)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(config)
	}
	f.Fuzz(func(t *testing.T, config []byte) {
		samples, rate := Parse(config)
		switch samples {
		case 480, 512, 960, 1024:
		default:
			t.Errorf("samples = %d", samples)
		}
		if rate != 0 && (rate < minRate || rate > maxRate) {
			t.Errorf("rate = %d", rate)
		}
	})
}
