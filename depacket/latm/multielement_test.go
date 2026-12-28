package latm

import (
	"bytes"
	"testing"
)

// secondOOBElement is a second out-of-band AudioMuxElement for the v3 config
// (numSubFrames 1, so two subframes): PayloadLengthInfo 02 / payload 66 77, then
// 03 / payload 88 99 AA.
var secondOOBElement = []byte{0x02, 0x66, 0x77, 0x03, 0x88, 0x99, 0xAA}

// v3AU is an access unit coded under the v3 config: 1024 samples at 44.1 kHz.
func v3AU(data ...byte) AU { return AU{Data: data, Samples: 1024, SampleRate: 44100} }

func wantAUs(t *testing.T, aus []AU, want ...AU) {
	t.Helper()
	if len(aus) != len(want) {
		t.Fatalf("AU count = %d, want %d", len(aus), len(want))
	}
	for i, au := range aus {
		if !bytes.Equal(au.Data, want[i].Data) {
			t.Errorf("aus[%d].Data = % x, want % x", i, au.Data, want[i].Data)
		}
		if au.Samples != want[i].Samples || au.SampleRate != want[i].SampleRate {
			t.Errorf("aus[%d] lasts %d/%d, want %d/%d", i, au.Samples, au.SampleRate, want[i].Samples, want[i].SampleRate)
		}
	}
}

// newV3 returns an out-of-band Depacketizer for the v3 config that has seen the end of an
// element, so it knows that a payload begins with one.
func newV3(t *testing.T) *Depacketizer {
	t.Helper()
	d, err := New(Config{StreamMuxConfig: v3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := d.Depacketize(v3Payload, true, 0); err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	return d
}

func TestOutOfBandTwoElements(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: false, StreamMuxConfig: v3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	payload := append(bytes.Clone(v3Payload), secondOOBElement...)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55), v3AU(0x66, 0x77), v3AU(0x88, 0x99, 0xAA))
}

func TestOutOfBandThreeElements(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: false, StreamMuxConfig: v3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	third := []byte{0x01, 0xCC, 0x02, 0xDD, 0xEE}
	payload := append(append(bytes.Clone(v3Payload), secondOOBElement...), third...)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	wantAUs(t, aus,
		v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55),
		v3AU(0x66, 0x77), v3AU(0x88, 0x99, 0xAA),
		v3AU(0xCC), v3AU(0xDD, 0xEE))
}

func TestOutOfBandTrailingPaddingDropped(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: false, StreamMuxConfig: v3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	payload := append(bytes.Clone(v3Payload), 0x00, 0x00, 0x00)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	// A wholly-zero remainder is padding, not a second element.
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55))
}

func TestOutOfBandZeroLengthElementIsParsedNotPadding(t *testing.T) {
	t.Parallel()
	d := newV3(t)
	// A second element whose first subframe is zero-length but whose remainder is
	// not all-zero must be parsed, locking the padding discriminator's boundary:
	// subframe0 len 0 (empty AU), subframe1 len 2 (AA BB).
	payload := append(bytes.Clone(v3Payload), 0x00, 0x02, 0xAA, 0xBB)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55), v3AU(), v3AU(0xAA, 0xBB))
}

func TestOutOfBandTrailingMalformedDeliversLeading(t *testing.T) {
	t.Parallel()
	d := newV3(t)
	// A second element declaring a 5-byte first subframe with only 2 bytes present
	// overflows; the complete leading element is still delivered (nil error).
	payload := append(bytes.Clone(v3Payload), 0x05, 0x11, 0x22)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: want nil (deliver leading), got %v", err)
	}
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55))
}

func TestElementCap(t *testing.T) {
	t.Parallel()
	// v3 has numSubFrames 1, so each minimal element {0x01,0xAA, 0x01,0xBB} yields
	// two access units. Both cases return nil error: at the cap every element is
	// delivered; over the cap the leading MaxMuxElements are delivered and the rest
	// dropped (the consumer treats a non-nil error as no usable access units, so
	// the cap must not use one).
	outOfBand := []byte{0x01, 0xAA, 0x01, 0xBB}
	w := &bitWriter{}
	w.write(1, 1) // useSameStreamMux
	for _, b := range outOfBand {
		w.write(uint64(b), 8)
	}
	w.byteAlign()
	for _, tc := range []struct {
		name     string
		inBand   bool
		element  []byte
		elements int
	}{
		{"exactly at cap", false, outOfBand, MaxMuxElements},
		{"over cap drops the excess", false, outOfBand, MaxMuxElements + 1},
		{"in-band, exactly at cap", true, w.bytes(), MaxMuxElements},
		{"in-band, over cap drops the excess", true, w.bytes(), MaxMuxElements + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := New(Config{MuxConfigPresent: tc.inBand, StreamMuxConfig: v3})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			// A first payload ends the stricter check that New begins with.
			if _, err := d.Depacketize(tc.element, true, 0); err != nil {
				t.Fatalf("Depacketize: %v", err)
			}
			aus, err := d.Depacketize(bytes.Repeat(tc.element, tc.elements), true, 0)
			if err != nil {
				t.Fatalf("Depacketize: want nil, got %v", err)
			}
			if len(aus) != MaxMuxElements*2 {
				t.Fatalf("AU count = %d, want %d", len(aus), MaxMuxElements*2)
			}
		})
	}
}

// buildInBandTwoElementsSameMux packs two in-band AudioMuxElements into one
// payload: element 1 sends the v3 config, element 2 reuses it (useSameStreamMux
// 1), the common multi-element shape. Each element is byte-aligned at its end.
func buildInBandTwoElementsSameMux() []byte {
	w := &bitWriter{}
	writeV3Header(w)
	w.write(2, 8)
	w.write(0x11, 8)
	w.write(0x22, 8)
	w.write(3, 8)
	w.write(0x33, 8)
	w.write(0x44, 8)
	w.write(0x55, 8)
	w.byteAlign()
	// Element 2: reuse the retained config.
	w.write(1, 1) // useSameStreamMux
	w.write(2, 8)
	w.write(0x66, 8)
	w.write(0x77, 8)
	w.write(3, 8)
	w.write(0x88, 8)
	w.write(0x99, 8)
	w.write(0xAA, 8)
	w.byteAlign()
	return w.bytes()
}

func TestInBandTwoElementsSameMux(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	aus, err := d.Depacketize(buildInBandTwoElementsSameMux(), true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55), v3AU(0x66, 0x77), v3AU(0x88, 0x99, 0xAA))

	// Disjoint-region correctness across the element boundary: mutating the last
	// AU (element 2) must not corrupt the first AU (element 1), proving every
	// element appends into its own region of the shared d.inBandData buffer.
	for i := range aus[3].Data {
		aus[3].Data[i] = 0xFF
	}
	if !bytes.Equal(aus[0].Data, []byte{0x11, 0x22}) {
		t.Errorf("aus[0].Data corrupted by mutating aus[3].Data: % x", aus[0].Data)
	}
}

func TestInBandTwoElementsResendConfig(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Two elements that each send a full config (useSameStreamMux 0), the second
	// one another rate and 960 samples. Each access unit keeps the length of its own
	// config. The double in-band config parse in one call must also stay memory-safe
	// (the ascBuf double-buffer swaps into the other backing array each time).
	second := buildInBandExplicitRate()
	second[6] |= 0x04 // frameLengthFlag
	payload := append(bytes.Clone(buildInBandTwoSubframes()), second...)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	wantAUs(t, aus,
		v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55),
		AU{Data: []byte{0xDE, 0xAD}, Samples: 960, SampleRate: 48000})
}

func TestInBandTrailingPaddingDropped(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	payload := append(bytes.Clone(buildInBandTwoSubframes()), 0x00, 0x00)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: %v", err)
	}
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55))
}

func TestInBandTrailingMalformedDeliversLeading(t *testing.T) {
	t.Parallel()
	d, err := New(Config{MuxConfigPresent: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// A valid element 1 (reuse config in element 2 would need a retained config;
	// element 1 supplies it) followed by a truncated element 2.
	payload := append(bytes.Clone(buildInBandTwoSubframes()), buildInBandTwoSubframesTruncated()...)
	aus, err := d.Depacketize(payload, true, 0)
	if err != nil {
		t.Fatalf("Depacketize: want nil (deliver leading), got %v", err)
	}
	wantAUs(t, aus, v3AU(0x11, 0x22), v3AU(0x33, 0x44, 0x55))
}
