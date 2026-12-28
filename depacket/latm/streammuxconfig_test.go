package latm

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"
)

// v1 is the out-of-band StreamMuxConfig test vector (hand-verified): AAC-LC,
// 44.1 kHz, stereo, one subframe, frameLengthType 0. Decodes to ASC 12 10.
var v1 = []byte{0x40, 0x00, 0x24, 0x20, 0x3F, 0xC0}

// v1ExplicitRate is a StreamMuxConfig whose ASC uses
// samplingFrequencyIndex 15 (the escape code for an explicit 24-bit
// sampling rate, here 48000 Hz = 0x00BB80), aot 2, channelConfiguration 2,
// frameLengthFlag 0. The ASC bit range this parses out is 5 bytes:
// 17 80 5D C0 10.
var v1ExplicitRate = []byte{0x40, 0x00, 0x2F, 0x00, 0xBB, 0x80, 0x20, 0x3F, 0xC0}

// v1UnsupportedAOT is a StreamMuxConfig whose audioObjectType is 23 (AAC-LD),
// which skipASC rejects.
var v1UnsupportedAOT = []byte{0x40, 0x01, 0x76, 0x20}

// v1ExtensionFlag is v1 with the ASC extensionFlag bit set to 1 instead of 0.
// In v1 that bit is bit 30 of the config (the last bit of the 16-bit ASC): the
// 6-bit position within byte3, whose value 1<<(7-6) == 0x02, so byte3 flips
// from 0x20 to 0x22. Everything else matches v1 (AAC-LC, 44.1 kHz, stereo).
// skipASC must reject it with ErrUnsupportedASC rather than mis-parse the
// unconsumed GASpecificConfig bits it announces.
var v1ExtensionFlag = []byte{0x40, 0x00, 0x24, 0x22, 0x3F, 0xC0}

// v1ChannelConfigZero is v1 with the ASC channelConfiguration field set to 0
// (byte3 0x20 -> 0x00, clearing the one set bit of the 4-bit field). Per ISO
// 14496-3 that signals the channel layout comes from a program_config_element
// this minimal parse does not decode, so skipASC must reject it with
// ErrUnsupportedASC rather than mis-parse the PCE bits as later mux fields.
var v1ChannelConfigZero = []byte{0x40, 0x00, 0x24, 0x00, 0x3F, 0xC0}

// v4 is the in-band AudioMuxElement test vector (hand-verified): useSameStreamMux
// 0, an inline StreamMuxConfig equal to v1, PayloadLengthInfo 03, payload
// AA BB CC, ByteAlign padding.
var v4 = []byte{0x20, 0x00, 0x12, 0x10, 0x1F, 0xE0, 0x1D, 0x55, 0xDE, 0x60}

// v5 is the in-band AudioMuxElement test vector paired with v4: useSameStreamMux
// 1, PayloadLengthInfo 03, payload AA BB CC, ByteAlign padding. Decodes by
// reusing v4's retained StreamMuxConfig.
var v5 = []byte{0x81, 0xD5, 0x5D, 0xE6, 0x00}

func TestInBandSingleAU(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	aus, err := d.Depacketize(v4, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	if len(aus) != 1 {
		t.Fatalf("AU count = %d, want 1", len(aus))
	}
	want := []byte{0xAA, 0xBB, 0xCC}
	if !bytes.Equal(aus[0].Data, want) {
		t.Errorf("Data = % x, want % x", aus[0].Data, want)
	}

	asc := d.AudioSpecificConfig()
	wantASC := []byte{0x12, 0x10}
	if !bytes.Equal(asc, wantASC) {
		t.Errorf("AudioSpecificConfig = % x, want % x", asc, wantASC)
	}
}

func TestInBandReuseConfig(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := d.Depacketize(v4, true, 0); err != nil {
		t.Fatalf("Depacketize(v4): %v", err)
	}

	aus, err := d.Depacketize(v5, true, 0)
	if err != nil {
		t.Fatalf("Depacketize(v5): %v", err)
	}
	if len(aus) != 1 {
		t.Fatalf("AU count = %d, want 1", len(aus))
	}
	want := []byte{0xAA, 0xBB, 0xCC}
	if !bytes.Equal(aus[0].Data, want) {
		t.Errorf("Data = % x, want % x", aus[0].Data, want)
	}
}

func TestInBandNoConfigFirst(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = d.Depacketize(v5, true, 0)
	if !errors.Is(err, ErrNoConfig) {
		t.Fatalf("err = %v, want ErrNoConfig", err)
	}
}

func TestResetDropsInBandConfig(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := d.Depacketize(v4, true, 0); err != nil {
		t.Fatalf("Depacketize(v4): %v", err)
	}

	d.Reset()

	_, err = d.Depacketize(v5, true, 0)
	if !errors.Is(err, ErrNoConfig) {
		t.Fatalf("err = %v, want ErrNoConfig", err)
	}
}

func TestASCExtraction(t *testing.T) {
	t.Parallel()

	t.Run("one subframe", func(t *testing.T) {
		t.Parallel()
		smc, asc, err := parseStreamMuxConfig(v1)
		if err != nil {
			t.Fatalf("parseStreamMuxConfig: %v", err)
		}
		wantASC := []byte{0x12, 0x10}
		if !bytes.Equal(asc, wantASC) {
			t.Errorf("asc = % x, want % x", asc, wantASC)
		}
		if smc.numSubFrames != 0 {
			t.Errorf("numSubFrames = %d, want 0", smc.numSubFrames)
		}
	})

	t.Run("explicit sampling rate", func(t *testing.T) {
		t.Parallel()
		_, asc, err := parseStreamMuxConfig(v1ExplicitRate)
		if err != nil {
			t.Fatalf("parseStreamMuxConfig: %v", err)
		}
		wantASC := []byte{0x17, 0x80, 0x5D, 0xC0, 0x10}
		if !bytes.Equal(asc, wantASC) {
			t.Errorf("asc = % x, want % x", asc, wantASC)
		}
	})

	t.Run("unsupported audio object type", func(t *testing.T) {
		t.Parallel()
		_, _, err := parseStreamMuxConfig(v1UnsupportedAOT)
		if !errors.Is(err, ErrUnsupportedASC) {
			t.Fatalf("err = %v, want ErrUnsupportedASC", err)
		}
	})

	t.Run("extensionFlag set", func(t *testing.T) {
		t.Parallel()
		_, _, err := parseStreamMuxConfig(v1ExtensionFlag)
		if !errors.Is(err, ErrUnsupportedASC) {
			t.Fatalf("err = %v, want ErrUnsupportedASC", err)
		}
	})

	t.Run("channelConfiguration zero", func(t *testing.T) {
		t.Parallel()
		_, _, err := parseStreamMuxConfig(v1ChannelConfigZero)
		if !errors.Is(err, ErrUnsupportedASC) {
			t.Fatalf("err = %v, want ErrUnsupportedASC", err)
		}
	})
}

// ascOnlyConfigs are configs from GStreamer's rtpmp4apay, which end after the ASC,
// and variations of them.
var ascOnlyConfigs = []struct {
	name, config string
	asc          string
	err          error
}{
	{"AAC-LC", "40002410", "1208", nil},
	{"SBR sync extension", "40002620adcb30", "131056e598", nil},
	{"SBR and PS sync extensions", "40002710adcb4a91", "138856e5a54880", nil},
	{"explicit SBR rate", "40002620adcbf00bb800", "131056e5f805dc00", nil},
	{"sync extension of another type", "40002620adec", "", ErrUnsupportedASC},
	{"sync extension without SBR", "40002410adca00", "120856e500", nil},
	{"complete, from FFmpeg", "400024103fc0", "1208", nil},
	{"ends within the byte of the ASC", "40002411", "", ErrTruncated},
	{"ends within a later field", "400024100f", "", ErrTruncated},
	{"ends within the sync extension", "40002620adcb", "", ErrTruncated},
	{"other data follows", "400024104f", "", ErrUnsupportedMux},
	{"ends within the length of the other data", "400024103fe0", "", ErrTruncated},
	{"AAC Scalable, layerNr 5", "4000642147f8", "3210a0", nil},
	{"AAC Scalable ends within layerNr", "40006420", "", ErrTruncated},
	{"HE-AAC", "400056231000", "2b118800", nil},
	{"HE-AAC v2", "4001d6131000", "eb098800", nil},
	{"HE-AAC, complete", "40005623101fe0", "2b118800", nil},
	{"HE-AAC, explicit SBR rate", "4000562f00bb8010", "2b17805dc00800", nil},
	{"SBR on AAC-LD", "40005623b8", "", ErrUnsupportedASC},
	{"HE-AAC ends ahead of the core type", "40005623", "", ErrTruncated},
	{"AAC-ELD, an escaped object type", "4001f1cc80", "", ErrUnsupportedASC},
	{"ends within an explicit rate", "40002f00", "", ErrTruncated},
	{"HE-AAC ends within the SBR rate", "4000562f00bb", "", ErrTruncated},
}

func unhex(tb testing.TB, s string) []byte {
	tb.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func TestNewConfigEndsAfterASC(t *testing.T) {
	t.Parallel()
	for _, tc := range ascOnlyConfigs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := New(Config{StreamMuxConfig: unhex(t, tc.config)})
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if err != nil {
				return
			}
			if asc, want := d.AudioSpecificConfig(), unhex(t, tc.asc); !bytes.Equal(asc, want) {
				t.Errorf("ASC = % x, want % x", asc, want)
			}
		})
	}

	// In-band the payload follows the config, so neither zeros nor a sync extension
	// may be taken for its end. Both are behind a zero bit for useSameStreamMux.
	for _, tc := range []struct {
		name, element string
		err           error
	}{
		{"in-band 40002410", "2000120800", ErrTruncated},
		{"in-band 40002620adcb30", "2000131056e59800", ErrUnsupportedMux},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := New(Config{MuxConfigPresent: true})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := d.Depacketize(unhex(t, tc.element), true, 0); !errors.Is(err, tc.err) {
				t.Errorf("err = %v, want %v", err, tc.err)
			}
		})
	}
}

// TestParseStreamMuxConfigRejects covers every ErrUnsupportedMux trigger in
// parseStreamMuxConfigBits reachable by flipping bits in v1
// (40 00 24 20 3F C0). numProgram != 0 is already covered by latm.New's
// TestNewRejects, so it is not repeated here. Each variant must be rejected
// with ErrUnsupportedMux.
func TestParseStreamMuxConfigRejects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		buf  []byte
	}{
		// audioMuxVersion is bit 0 (v1 byte0 0x40 = 0b01000000); set it -> 0xC0.
		{"audioMuxVersion", []byte{0xC0, 0x00, 0x24, 0x20, 0x3F, 0xC0}},
		// allStreamsSameTimeFraming is bit 1 (the set bit of 0x40); clear it -> 0x00.
		{"allStreamsSameTimeFraming", []byte{0x00, 0x00, 0x24, 0x20, 0x3F, 0xC0}},
		// numLayer is bits 12-14, in byte1; set bit 14 (0x02) -> numLayer 1,
		// leaving numProgram (bits 8-11) still 0.
		{"numLayer", []byte{0x40, 0x02, 0x24, 0x20, 0x3F, 0xC0}},
		// frameLengthType is bits 31-33 (spanning byte3/byte4), read after the
		// ASC; set bit 33 (byte4 0x3F -> 0x7F) -> frameLengthType 1. The ASC
		// bytes are untouched, so skipASC still succeeds before the reject.
		{"frameLengthType", []byte{0x40, 0x00, 0x24, 0x20, 0x7F, 0xC0}},
		// otherDataPresent is bit 42; the length behind it is one more than an element
		// of MaxMuxSlotBytes holds.
		{"otherDataLenBits", []byte{0x40, 0x00, 0x24, 0x20, 0x3F, 0xF0, 0x88, 0x00, 0x04}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := parseStreamMuxConfig(tc.buf)
			if !errors.Is(err, ErrUnsupportedMux) {
				t.Fatalf("err = %v, want ErrUnsupportedMux", err)
			}
		})
	}
}

// TestParseStreamMuxConfigTruncated covers a StreamMuxConfig that ends
// mid-field inside skipASC: v1 truncated to 2 bytes consumes the 15 mux-header
// bits, leaving one bit before audioObjectType's 5-bit read runs off the end.
func TestParseStreamMuxConfigTruncated(t *testing.T) {
	t.Parallel()
	_, _, err := parseStreamMuxConfig(v1[:2])
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("err = %v, want ErrTruncated", err)
	}
}

// TestParseStreamMuxConfigCoreCoderDelay parses buildStreamMuxConfigCoreCoderDelay
// (dependsOnCoreCoder 1, coreCoderDelay 0x123) deterministically, asserting the
// extracted ASC, not just no-panic under the fuzzer. The 14 coreCoderDelay bits
// land inside the ASC, so this is the only test that pins the exact ASC bytes for
// that branch.
func TestParseStreamMuxConfigCoreCoderDelay(t *testing.T) {
	t.Parallel()
	smc, asc, err := parseStreamMuxConfig(buildStreamMuxConfigCoreCoderDelay())
	if err != nil {
		t.Fatalf("parseStreamMuxConfig: %v", err)
	}
	wantASC := []byte{0x12, 0x12, 0x09, 0x18}
	if !bytes.Equal(asc, wantASC) {
		t.Errorf("asc = % x, want % x", asc, wantASC)
	}
	if smc.numSubFrames != 0 {
		t.Errorf("numSubFrames = %d, want 0", smc.numSubFrames)
	}
}

// TestInBandSeedFromConfig covers the RFC 3016 config= seed: when cpresent=1
// but the SDP also carries a StreamMuxConfig, New seeds the retained config so
// a first AudioMuxElement that sets useSameStreamMux=1 decodes immediately
// instead of stalling with ErrNoConfig.
func TestInBandSeedFromConfig(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true, StreamMuxConfig: v1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if asc := d.AudioSpecificConfig(); !bytes.Equal(asc, []byte{0x12, 0x10}) {
		t.Fatalf("AudioSpecificConfig = % x, want 12 10 (seed installed at New)", asc)
	}
	// v5 sets useSameStreamMux=1 as the FIRST packet: without the seed this was
	// ErrNoConfig.
	aus, err := d.Depacketize(v5, true, 0)
	if err != nil {
		t.Fatalf("Depacketize(v5) as first packet: %v", err)
	}
	if len(aus) != 1 {
		t.Fatalf("AU count = %d, want 1", len(aus))
	}
	if want := []byte{0xAA, 0xBB, 0xCC}; !bytes.Equal(aus[0].Data, want) {
		t.Errorf("Data = % x, want % x", aus[0].Data, want)
	}
}

// TestInBandSeedReAppliedOnReset covers the SSRC-reset re-seed: a config= seed
// is a persistent baseline, so Reset (called on an SSRC change) re-establishes
// it rather than dropping it. Contrast TestResetDropsInBandConfig, where a
// seedless in-band config is cleared and the following useSameStreamMux=1
// packet fails.
func TestInBandSeedReAppliedOnReset(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true, StreamMuxConfig: v1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := d.Depacketize(v5, true, 0); err != nil {
		t.Fatalf("Depacketize(v5) before reset: %v", err)
	}

	d.Reset()

	if asc := d.AudioSpecificConfig(); !bytes.Equal(asc, []byte{0x12, 0x10}) {
		t.Fatalf("AudioSpecificConfig = % x after Reset, want 12 10 (seed re-applied)", asc)
	}
	aus, err := d.Depacketize(v5, true, 0)
	if err != nil {
		t.Fatalf("Depacketize(v5) after reset: %v, want the seed to survive", err)
	}
	if len(aus) != 1 {
		t.Fatalf("AU count = %d, want 1", len(aus))
	}
	if want := []byte{0xAA, 0xBB, 0xCC}; !bytes.Equal(aus[0].Data, want) {
		t.Errorf("Data = % x, want % x", aus[0].Data, want)
	}
}

// TestInBandSeedMalformedIgnored covers the soft-ignore policy: a malformed
// optional config= seed in the in-band mode does not fail New, and the stream
// still self-describes via a later useSameStreamMux=0 packet.
func TestInBandSeedMalformedIgnored(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true, StreamMuxConfig: v1UnsupportedAOT})
	if err != nil {
		t.Fatalf("New with a malformed seed: %v, want nil (the seed is optional)", err)
	}
	if asc := d.AudioSpecificConfig(); asc != nil {
		t.Errorf("AudioSpecificConfig = % x, want nil (malformed seed ignored)", asc)
	}
	// The seed was ignored, so a first useSameStreamMux=1 packet still stalls.
	if _, err := d.Depacketize(v5, true, 0); !errors.Is(err, ErrNoConfig) {
		t.Fatalf("Depacketize(v5) = %v, want ErrNoConfig (seed ignored)", err)
	}
	// A useSameStreamMux=0 packet carries the config inline and self-describes.
	aus, err := d.Depacketize(v4, true, 0)
	if err != nil {
		t.Fatalf("Depacketize(v4): %v", err)
	}
	if len(aus) != 1 {
		t.Fatalf("AU count = %d, want 1", len(aus))
	}
	if want := []byte{0xAA, 0xBB, 0xCC}; !bytes.Equal(aus[0].Data, want) {
		t.Errorf("Data = % x, want % x", aus[0].Data, want)
	}
	if asc := d.AudioSpecificConfig(); !bytes.Equal(asc, []byte{0x12, 0x10}) {
		t.Errorf("AudioSpecificConfig = % x after v4, want 12 10", asc)
	}
}

// TestInBandSeedThenDifferentInlineConfigUpdatesASC proves that seeding the
// retained config at New does not mask a genuine mid-stream config change: a
// later useSameStreamMux=0 packet carrying a DIFFERENT StreamMuxConfig replaces
// the seed, so AudioSpecificConfig reports the new ASC (which deliverLATM then
// re-announces via OnCodecUpdate, covered at the rtsp layer).
func TestInBandSeedThenDifferentInlineConfigUpdatesASC(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true, StreamMuxConfig: v1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if asc := d.AudioSpecificConfig(); !bytes.Equal(asc, []byte{0x12, 0x10}) {
		t.Fatalf("seed ASC = % x, want 12 10", asc)
	}
	// buildInBandExplicitRate is a useSameStreamMux=0 AudioMuxElement whose
	// inline config differs from the seed (ASC 17 80 5D C0 10).
	if _, err := d.Depacketize(buildInBandExplicitRate(), true, 0); err != nil {
		t.Fatalf("Depacketize(explicit-rate inline config): %v", err)
	}
	if asc := d.AudioSpecificConfig(); !bytes.Equal(asc, ascExplicitRate) {
		t.Errorf("ASC after a different inline config = % x, want % x", asc, ascExplicitRate)
	}
}
