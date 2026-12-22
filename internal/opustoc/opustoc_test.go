package opustoc

import "testing"

func TestSamples(t *testing.T) {
	t.Parallel()
	// One frame per configuration number, RFC 6716 table 2.
	for config, want := range []int{
		480, 960, 1920, 2880, // SILK narrowband
		480, 960, 1920, 2880, // SILK mediumband
		480, 960, 1920, 2880, // SILK wideband
		480, 960, // hybrid super-wideband
		480, 960, // hybrid fullband
		120, 240, 480, 960, // CELT narrowband
		120, 240, 480, 960, // CELT wideband
		120, 240, 480, 960, // CELT super-wideband
		120, 240, 480, 960, // CELT fullband
	} {
		if got := Samples([]byte{byte(config) << 3}); got != want {
			t.Errorf("config %d: Samples = %d, want %d", config, got, want)
		}
	}

	const (
		silk60 = 3 << 3
		celt2  = 16 << 3 // 2.5 ms
	)
	for _, tc := range []struct {
		name   string
		packet []byte
		want   int
	}{
		{"empty", nil, 0},
		{"stereo flag", []byte{silk60 | 0x4}, 2880},
		{"code 1, two equal frames", []byte{silk60 | 1}, 5760},
		{"code 2, two frames", []byte{silk60 | 2}, 5760},
		{"code 3 without a count", []byte{silk60 | 3}, 0},
		{"code 3, no frames", []byte{silk60 | 3, 0xc0}, 0},
		{"code 3, VBR and padding flags", []byte{silk60 | 3, 0xc0 | 1}, 2880},
		{"code 3, 120 ms", []byte{celt2 | 3, 48}, 5760},
		{"code 3, over 120 ms", []byte{celt2 | 3, 49}, 0},
	} {
		if got := Samples(tc.packet); got != tc.want {
			t.Errorf("%s: Samples = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func FuzzSamples(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x78, 1, 2})
	f.Add([]byte{0x83, 48})
	f.Fuzz(func(t *testing.T, packet []byte) {
		if n := Samples(packet); n < 0 || n > maxSamples || n%120 != 0 {
			t.Errorf("Samples = %d, want a multiple of 120 up to %d", n, maxSamples)
		}
	})
}
