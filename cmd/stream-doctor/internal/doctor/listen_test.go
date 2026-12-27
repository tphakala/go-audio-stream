package doctor

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	aac "github.com/tphakala/go-aac"
	aacpcm "github.com/tphakala/go-aac/pcm"
	"github.com/tphakala/go-opus/opus"
	wav "github.com/tphakala/go-wav"
	wavpcm "github.com/tphakala/go-wav/pcm"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp"
)

// fillSine fills buf (interleaved int16 PCM) with a low-amplitude sine
// wave, continuing the phase from startSample so consecutive calls produce
// a continuous tone across packet or frame boundaries.
func fillSine(buf []int16, sampleRate, channels, startSample int) {
	const freq = 440.0
	const amp = 8000
	n := len(buf) / channels
	for i := range n {
		s := int16(amp * math.Sin(2*math.Pi*freq*float64(startSample+i)/float64(sampleRate)))
		for c := range channels {
			buf[i*channels+c] = s
		}
	}
}

// decodeTestWAV decodes a WAV produced by the doctor through go-wav's
// one-shot reader, so a go-wav signature change touches this one function.
// go-wav does not report a truncated file (it returns what is present and
// keeps the header's declared count), so when the header declares a length
// the helper requires the decoded audio to match it.
func decodeTestWAV(t *testing.T, wavBytes []byte) ([]byte, wav.StreamInfo) {
	t.Helper()
	decoded, info, err := wavpcm.DecodeInterleaved(bytes.NewReader(wavBytes))
	if err != nil {
		t.Fatalf("decoding WAV output: %v", err)
	}
	if err := checkDeclaredLength(info, decoded); err != nil {
		t.Fatal(err)
	}
	return decoded, info
}

// checkDeclaredLength returns an error when the header declares a frame count
// that the decoded audio does not match. A header with no declared length
// (a streamed encode into a non-seekable writer) has nothing to compare.
func checkDeclaredLength(info wav.StreamInfo, decoded []byte) error {
	if info.TotalFrames == 0 {
		return nil
	}
	frameBytes := info.Channels * info.BitDepth / 8
	if frameBytes <= 0 {
		return fmt.Errorf("decoded StreamInfo has no frame width: %+v", info)
	}
	if len(decoded)%frameBytes != 0 || uint64(len(decoded)/frameBytes) != info.TotalFrames {
		return fmt.Errorf("header declares %d frames but the file carries %d bytes of audio (truncated, or the size was not patched)", info.TotalFrames, len(decoded))
	}
	return nil
}

// decodeWrittenWAV is decodeTestWAV for a --wav file the doctor wrote. That
// file is seekable, so its header must have been patched with a length.
func decodeWrittenWAV(t *testing.T, wavBytes []byte) ([]byte, wav.StreamInfo) {
	t.Helper()
	decoded, info := decodeTestWAV(t, wavBytes)
	if info.TotalFrames == 0 {
		t.Fatalf("--wav file declares no length, want a patched header: %+v", info)
	}
	return decoded, info
}

// TestCheckDeclaredLength pins the truncation check the decode helpers rely
// on: go-wav reports a file cut short as a clean end of stream and keeps the
// header's declared frame count, so only this comparison notices it.
func TestCheckDeclaredLength(t *testing.T) {
	t.Parallel()
	const sampleRate, channels, frames = 8000, 2, 160
	pcm := make([]byte, frames*channels*2)
	var full bytes.Buffer
	cfg := wavpcm.Config{SampleRate: sampleRate, BitDepth: 16, Channels: channels, Format: wav.SampleFormatPCM}
	if err := wavpcm.EncodeInterleaved(&full, cfg, pcm); err != nil {
		t.Fatalf("encoding: %v", err)
	}
	frameBytes := channels * 2

	tests := []struct {
		name    string
		cut     int
		wantErr bool
	}{
		{"complete", 0, false},
		{"one byte short", 1, true},
		{"one frame short", frameBytes, true},
		{"half the audio missing", len(pcm) / 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wavBytes := full.Bytes()[:full.Len()-tt.cut]
			decoded, info, err := wavpcm.DecodeInterleaved(bytes.NewReader(wavBytes))
			if err != nil {
				t.Fatalf("decoding: %v", err)
			}
			if info.TotalFrames != frames {
				t.Fatalf("declared frames = %d, want %d", info.TotalFrames, frames)
			}
			if err := checkDeclaredLength(info, decoded); (err != nil) != tt.wantErr {
				t.Errorf("checkDeclaredLength = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}

	t.Run("no declared length", func(t *testing.T) {
		t.Parallel()
		info := wav.StreamInfo{SampleRate: sampleRate, Channels: channels, BitDepth: 16}
		if err := checkDeclaredLength(info, pcm[:3]); err != nil {
			t.Errorf("checkDeclaredLength with no declared length = %v, want nil", err)
		}
	})
	t.Run("zero frame width", func(t *testing.T) {
		t.Parallel()
		info := wav.StreamInfo{TotalFrames: 1}
		if err := checkDeclaredLength(info, pcm); err == nil {
			t.Error("checkDeclaredLength with no frame width = nil, want an error")
		}
	})
}

// wantFrames requires the result to report want frames and the decoded audio to
// hold exactly those. A streamed encode declares no length in its header, so
// nothing else notices when one is cut short.
func wantFrames(t *testing.T, res ListenResult, decoded []byte, want int) {
	t.Helper()
	if res.Frames != want || len(decoded) != want*res.Channels*2 {
		t.Errorf("res.Frames = %d and %d bytes of audio, want %d frames of %d channels", res.Frames, len(decoded), want, res.Channels)
	}
}

func TestWriteWAVG711MuLaw(t *testing.T) {
	t.Parallel()
	const sampleRate = 8000
	const channels = 1

	// A known s16le ramp, as the library would deliver for PCMU: Frame.Data
	// is already companded to linear PCM by the time it reaches the doctor.
	ramp := make([]int16, 300)
	for i := range ramp {
		ramp[i] = int16(i*100 - 15000)
	}
	pcmBytes := int16sToLE(ramp)

	frames := []CapturedFrame{
		{Data: bytes.Clone(pcmBytes[:200])},
		{Data: bytes.Clone(pcmBytes[200:400])},
		{Data: bytes.Clone(pcmBytes[400:])},
	}
	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecG711{Law: audiostream.MuLaw},
		ClockRate: sampleRate, Channels: channels,
	}

	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	if !res.Written || res.Skipped {
		t.Fatalf("res = %+v, want Written", res)
	}
	if res.SampleRate != sampleRate || res.Channels != channels {
		t.Errorf("res sample rate/channels = %d/%d, want %d/%d", res.SampleRate, res.Channels, sampleRate, channels)
	}
	if res.Frames != len(ramp) {
		t.Errorf("res.Frames = %d, want %d", res.Frames, len(ramp))
	}

	decoded, info := decodeTestWAV(t, buf.Bytes())
	if info.SampleRate != sampleRate || info.Channels != channels || info.BitDepth != 16 {
		t.Errorf("decoded StreamInfo = %+v, want %d Hz, %d ch, 16-bit", info, sampleRate, channels)
	}
	if !bytes.Equal(decoded, pcmBytes) {
		t.Error("decoded PCM does not round-trip byte for byte")
	}
}

func TestWriteWAVL16(t *testing.T) {
	t.Parallel()
	const sampleRate = 8000
	const channels = 1

	// A known s16le ramp, as the library delivers for L16: the RTP payload
	// arrives big-endian and the library byte-swaps it to little-endian
	// before Frame.Data reaches the doctor, so this is already the shape
	// writeWAVPCM's pass-through expects.
	ramp := make([]int16, 300)
	for i := range ramp {
		ramp[i] = int16(i*100 - 15000)
	}
	pcmBytes := int16sToLE(ramp)

	frames := []CapturedFrame{
		{Data: bytes.Clone(pcmBytes[:200])},
		{Data: bytes.Clone(pcmBytes[200:400])},
		{Data: bytes.Clone(pcmBytes[400:])},
	}
	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecL16{ClockRate: sampleRate, Channels: channels},
		ClockRate: sampleRate, Channels: channels,
	}

	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	if !res.Written || res.Skipped {
		t.Fatalf("res = %+v, want Written", res)
	}
	if res.SampleRate != sampleRate || res.Channels != channels {
		t.Errorf("res sample rate/channels = %d/%d, want %d/%d", res.SampleRate, res.Channels, sampleRate, channels)
	}
	if res.Frames != len(ramp) {
		t.Errorf("res.Frames = %d, want %d", res.Frames, len(ramp))
	}

	decoded, info := decodeTestWAV(t, buf.Bytes())
	if info.SampleRate != sampleRate || info.Channels != channels || info.BitDepth != 16 {
		t.Errorf("decoded StreamInfo = %+v, want %d Hz, %d ch, 16-bit", info, sampleRate, channels)
	}
	if !bytes.Equal(decoded, pcmBytes) {
		t.Error("decoded PCM does not round-trip byte for byte")
	}
}

// opusListenFrames returns a sine tone as Opus packets of 20 ms.
func opusListenFrames(t *testing.T, channels, numPackets int) []CapturedFrame {
	t.Helper()
	const sampleRate = 48000
	const samplesPerFrame = sampleRate / 1000 * 20

	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: sampleRate, Channels: channels})
	if err != nil {
		t.Fatalf("opus.NewEncoder: %v", err)
	}
	pcmBuf := make([]int16, samplesPerFrame*channels)
	packetBuf := make([]byte, 1276)
	frames := make([]CapturedFrame, 0, numPackets)
	for p := range numPackets {
		fillSine(pcmBuf, sampleRate, channels, p*samplesPerFrame)
		n, encErr := enc.Encode(pcmBuf, packetBuf)
		if encErr != nil {
			t.Fatalf("Encode packet %d: %v", p, encErr)
		}
		frames = append(frames, CapturedFrame{Data: bytes.Clone(packetBuf[:n]), PTS: time.Duration(p) * 20 * time.Millisecond})
	}
	return frames
}

func TestWriteWAVOpus(t *testing.T) {
	t.Parallel()
	const sampleRate = 48000
	const channels = 2
	const samplesPerFrame = sampleRate / 1000 * 20 // 20 ms, a valid Opus frame duration
	const numPackets = 10

	frames := opusListenFrames(t, channels, numPackets)
	track := rtsp.Track{ID: 0, Media: audiostream.MediaAudio, Codec: audiostream.CodecOpus{}, ClockRate: sampleRate, Channels: channels}
	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	if !res.Written || res.Skipped {
		t.Fatalf("res = %+v, want Written", res)
	}
	if res.SampleRate != sampleRate || res.Channels != channels {
		t.Errorf("res sample rate/channels = %d/%d, want %d/%d", res.SampleRate, res.Channels, sampleRate, channels)
	}

	decoded, info := decodeTestWAV(t, buf.Bytes())
	if info.SampleRate != sampleRate || info.Channels != channels || info.BitDepth != 16 {
		t.Errorf("decoded StreamInfo = %+v, want %d Hz, %d ch, 16-bit", info, sampleRate, channels)
	}
	wantFrames(t, res, decoded, numPackets*samplesPerFrame)
}

func TestWriteWAVAAC(t *testing.T) {
	t.Parallel()
	// go-aac's low-level encoder codes at 44100 or 48000 Hz only; there is
	// no way to encode at the walkthrough's illustrative 16000 Hz, so this
	// integration test uses the encoder's own supported rate and asserts
	// against that.
	const sampleRate = 48000
	const channels = 2
	const numFrames = 5

	frames, asc := aacListenFrames(t, sampleRate, channels, numFrames)

	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecAAC{AudioSpecificConfig: asc},
		ClockRate: sampleRate, Channels: channels,
	}
	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	if !res.Written || res.Skipped {
		t.Fatalf("res = %+v, want Written", res)
	}
	if res.SampleRate != sampleRate || res.Channels != channels {
		t.Errorf("res sample rate/channels = %d/%d, want %d/%d", res.SampleRate, res.Channels, sampleRate, channels)
	}

	decoded, info := decodeTestWAV(t, buf.Bytes())
	if info.SampleRate != sampleRate || info.Channels != channels || info.BitDepth != 16 {
		t.Errorf("decoded StreamInfo = %+v, want %d Hz, %d ch, 16-bit", info, sampleRate, channels)
	}
	wantFrames(t, res, decoded, len(frames)*aac.FrameSize)
}

func TestWriteWAVUnsupported(t *testing.T) {
	t.Parallel()
	track := rtsp.Track{ID: 1, Media: audiostream.MediaVideo, Codec: audiostream.CodecUnknown{RTPMap: testH264}, ClockRate: 90000}
	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, []CapturedFrame{{Data: []byte{1, 2, 3}}}, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	if !res.Skipped || res.Written {
		t.Fatalf("res = %+v, want Skipped and not Written", res)
	}
	if res.SkipReason == "" {
		t.Error("SkipReason is empty")
	}
	if buf.Len() != 0 {
		t.Errorf("buf.Len() = %d, want 0 for an unsupported codec", buf.Len())
	}
}

// A unit the decoder rejects costs only itself: the rest of the capture decodes as
// if it had never been there.
func TestWriteWAVAACSkipsCorruptUnits(t *testing.T) {
	t.Parallel()
	clean, asc := aacListenFrames(t, 48000, 1, 5)
	corrupt := []CapturedFrame{
		{Data: bytes.Repeat([]byte{0xde, 0xad}, 200)}, // ErrUnsupportedSBR
		{Data: clean[0].Data[:len(clean[0].Data)/2]},  // ErrCorruptStream, and another window shape than units 2 and 3
	}
	track := rtsp.Track{Codec: audiostream.CodecAAC{AudioSpecificConfig: asc}}

	var want, got bytes.Buffer
	wantRes, err := writeWAV(&want, track, clean, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	gotRes, err := writeWAV(&got, track, slices.Concat(corrupt, clean[:3], corrupt, clean[3:]), time.Time{})
	if err != nil {
		t.Fatalf("writeWAV with corrupt units: %v", err)
	}
	if gotRes != wantRes || !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Errorf("corrupt units changed the output: %+v, want %+v", gotRes, wantRes)
	}
}

// The bext chunk and the reported start name the WAV's first sample, so frames before
// it that supply no audio must move the start along.
func TestWriteWAVUnusableStartKeepsClock(t *testing.T) {
	t.Parallel()
	aacFrames, asc := aacListenFrames(t, 48000, 1, 5)
	pcmFrames := make([]CapturedFrame, 5)
	for i := range pcmFrames {
		pcmFrames[i] = CapturedFrame{Data: make([]byte, 320), PTS: time.Duration(i) * 20 * time.Millisecond}
	}
	for _, tc := range []struct {
		name     string
		codec    audiostream.Codec
		frames   []CapturedFrame
		unusable []byte
	}{
		{"AAC", audiostream.CodecAAC{AudioSpecificConfig: asc}, aacFrames, bytes.Repeat([]byte{0xde, 0xad}, 200)},
		{"Opus", audiostream.CodecOpus{}, opusListenFrames(t, 1, 5), []byte{0xff}},
		{"G.711", audiostream.CodecG711{Law: audiostream.MuLaw}, pcmFrames, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			track, frames := rtsp.Track{Codec: tc.codec, ClockRate: 8000}, tc.frames
			// A capture does not have to start at PTS 0.
			for i := range frames {
				frames[i].PTS += time.Second
			}
			start := time.Date(2026, 8, 4, 9, 12, 0, 0, time.UTC)

			var want, got bytes.Buffer
			wantRes, err := writeWAV(&want, track, frames[2:], start.Add(frames[2].PTS-frames[0].PTS))
			if err != nil {
				t.Fatalf("writeWAV: %v", err)
			}
			frames[0].Data, frames[1].Data = tc.unusable, tc.unusable
			gotRes, err := writeWAV(&got, track, frames, start)
			if err != nil {
				t.Fatalf("writeWAV with an unusable start: %v", err)
			}
			if gotRes != wantRes || !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Errorf("result = %+v, want %+v and the same bytes, bext chunk included", gotRes, wantRes)
			}

			// Without a sender clock there is no start to move.
			undated, err := writeWAV(&bytes.Buffer{}, track, frames, time.Time{})
			if err != nil {
				t.Fatalf("writeWAV without a sender clock: %v", err)
			}
			if !undated.SenderStart.IsZero() {
				t.Errorf("SenderStart = %v without a sender clock, want the zero time", undated.SenderStart)
			}
		})
	}
}

// A capture in which nothing decodes must be reported as Skipped, never as a
// successfully written, empty WAV.
func TestWriteWAVAllCorrupt(t *testing.T) {
	t.Parallel()
	_, asc := aacListenFrames(t, 48000, 1, 1)
	for _, tc := range []struct {
		name   string
		codec  audiostream.Codec
		frames []CapturedFrame
		reason string
	}{
		// Structurally invalid Opus packets (RFC 6716: a code 3 packet needs a
		// frame count byte after the TOC; a code 1 packet needs an even payload
		// so the two frames split equally).
		{"opus", audiostream.CodecOpus{}, []CapturedFrame{{Data: []byte{0xff}}, {Data: []byte{0x01, 0x00}}}, "opus: "},
		// The decoder's own reason is the only hint that a stream may be HE-AAC.
		{"aac", audiostream.CodecAAC{AudioSpecificConfig: asc}, []CapturedFrame{{Data: bytes.Repeat([]byte{0xde, 0xad}, 200)}},
			"aac: no access units decoded: " + aacpcm.ErrUnsupportedSBR.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			res, err := writeWAV(&buf, rtsp.Track{Codec: tc.codec, Channels: 2}, tc.frames, time.Time{})
			if err != nil {
				t.Fatalf("writeWAV returned an error instead of a Skipped result: %v", err)
			}
			if !res.Skipped || res.Written || !strings.HasPrefix(res.SkipReason, tc.reason) {
				t.Errorf("res = %+v, want Skipped with a reason that starts with %q", res, tc.reason)
			}
		})
	}
}

func TestWriteWAVAACCorruptASC(t *testing.T) {
	t.Parallel()
	// A single byte cannot hold a valid AudioSpecificConfig (object type,
	// sample rate index, and channel config need at least 13 bits), so
	// decoder construction fails; the quirk must be reported as Skipped,
	// never as an error or a panic.
	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecAAC{AudioSpecificConfig: []byte{0x00}},
		ClockRate: 48000, Channels: 1,
	}
	frames := []CapturedFrame{{Data: []byte{0xde, 0xad, 0xbe, 0xef}}}

	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV returned an error instead of a Skipped result: %v", err)
	}
	if !res.Skipped || res.Written {
		t.Fatalf("res = %+v, want Skipped and not Written", res)
	}
	if !strings.HasPrefix(res.SkipReason, "aac:") {
		t.Errorf("SkipReason = %q, want an \"aac:\" prefix", res.SkipReason)
	}
}

func TestWriteWAVLATM(t *testing.T) {
	t.Parallel()
	// MP4A-LATM delivers the same AAC access units as CodecAAC, so the doctor
	// decodes them through the shared AAC path using the LATM track's ASC. Reuse
	// the AAC listen fixtures (go-aac codes at 44100/48000 Hz only) and assert an
	// out-of-band LATM track decodes to the same PCM shape.
	const sampleRate = 48000
	const channels = 1
	const numFrames = 5

	frames, asc := aacListenFrames(t, sampleRate, channels, numFrames)

	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecMP4ALATM{AudioSpecificConfig: asc},
		ClockRate: sampleRate, Channels: channels,
	}
	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	if !res.Written || res.Skipped {
		t.Fatalf("res = %+v, want Written", res)
	}
	if res.SampleRate != sampleRate || res.Channels != channels {
		t.Errorf("res sample rate/channels = %d/%d, want %d/%d", res.SampleRate, res.Channels, sampleRate, channels)
	}
	decoded, info := decodeTestWAV(t, buf.Bytes())
	if info.SampleRate != sampleRate || info.Channels != channels || info.BitDepth != 16 {
		t.Errorf("decoded StreamInfo = %+v, want %d Hz, %d ch, 16-bit", info, sampleRate, channels)
	}
	wantFrames(t, res, decoded, len(frames)*aac.FrameSize)

	// MP4A-LATM delivers AAC access units, so decoding the same frames and ASC
	// through a CodecAAC track must yield byte-identical WAV output. This proves
	// the LATM path shares the AAC decode rather than merely producing some
	// decodable WAV.
	aacTrack := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecAAC{AudioSpecificConfig: asc},
		ClockRate: sampleRate, Channels: channels,
	}
	var aacBuf bytes.Buffer
	if _, aerr := writeWAV(&aacBuf, aacTrack, frames, time.Time{}); aerr != nil {
		t.Fatalf("writeWAV(aac reference): %v", aerr)
	}
	if !bytes.Equal(buf.Bytes(), aacBuf.Bytes()) {
		t.Error("LATM WAV output differs from the AAC decode of the same access units and ASC")
	}
}

func TestWriteWAVLATMNoASC(t *testing.T) {
	t.Parallel()
	// An in-band LATM track (cpresent=1) learns its ASC from the stream. Until it
	// does, the client rejects every packet, so the capture holds no frames, and the
	// reason has to name the missing config rather than the empty capture.
	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecMP4ALATM{MuxConfigPresent: true},
		ClockRate: 48000, Channels: 1,
	}

	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, nil, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV returned an error instead of a Skipped result: %v", err)
	}
	if !res.Skipped || res.Written {
		t.Fatalf("res = %+v, want Skipped and not Written", res)
	}
	// Assert the guard's exact message, not just a "latm:" prefix: the shared
	// decoder also rejects an empty ASC with a "latm:"-prefixed reason, so a
	// prefix check would still pass if the guard were removed. The full message
	// flips only when the empty-ASC guard produces it.
	const wantReason = "latm: no AudioSpecificConfig (in-band config not yet learned)"
	if res.SkipReason != wantReason {
		t.Errorf("SkipReason = %q, want %q", res.SkipReason, wantReason)
	}
}

func TestWriteWAVLATMOutOfBandNoASC(t *testing.T) {
	t.Parallel()
	// An out-of-band LATM track (cpresent=0) whose StreamMuxConfig failed to
	// parse reaches the doctor with no ASC (rtsp.resolveLATMASC leaves it nil).
	// The skip reason must name the out-of-band cause, not the in-band one.
	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecMP4ALATM{MuxConfigPresent: false},
		ClockRate: 48000, Channels: 1,
	}
	frames := []CapturedFrame{{Data: []byte{0xde, 0xad}}}

	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV: %v", err)
	}
	const wantReason = "latm: no AudioSpecificConfig (out-of-band StreamMuxConfig missing or did not parse)"
	if !res.Skipped || res.Written || res.SkipReason != wantReason {
		t.Fatalf("res = %+v, want Skipped with reason %q", res, wantReason)
	}
}

func TestWriteWAVLATMCorruptASC(t *testing.T) {
	t.Parallel()
	// A non-empty but invalid ASC passes the empty-ASC guard and reaches the
	// shared AAC decoder, which refuses to construct against it. The quirk must
	// Skip (never error or panic), and the reason must be labeled "latm:", which
	// pins the reasonPrefix the LATM wrapper passes into the shared helper (an
	// "aac" typo there would surface an "aac:" reason on a LATM track).
	track := rtsp.Track{
		ID: 0, Media: audiostream.MediaAudio,
		Codec:     audiostream.CodecMP4ALATM{AudioSpecificConfig: []byte{0x00}},
		ClockRate: 48000, Channels: 1,
	}
	frames := []CapturedFrame{{Data: []byte{0xde, 0xad, 0xbe, 0xef}}}

	var buf bytes.Buffer
	res, err := writeWAV(&buf, track, frames, time.Time{})
	if err != nil {
		t.Fatalf("writeWAV returned an error instead of a Skipped result: %v", err)
	}
	if !res.Skipped || res.Written {
		t.Fatalf("res = %+v, want Skipped and not Written", res)
	}
	if !strings.HasPrefix(res.SkipReason, "latm:") {
		t.Errorf("SkipReason = %q, want a \"latm:\" prefix", res.SkipReason)
	}
}
