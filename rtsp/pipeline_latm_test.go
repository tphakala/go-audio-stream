package rtsp

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/depacket/latm"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// LATM test vectors shared with depacket/latm.

// latmV1 is the out-of-band StreamMuxConfig vector V1: AAC-LC, 44.1 kHz,
// stereo, one subframe, frameLengthType 0. Decodes to ASC 12 10.
var latmV1 = []byte{0x40, 0x00, 0x24, 0x20, 0x3F, 0xC0}

// latmV2 is the out-of-band AudioMuxElement vector V2 paired with V1: one
// subframe, PayloadLengthInfo 03, payload AA BB CC.
var latmV2 = []byte{0x03, 0xAA, 0xBB, 0xCC}

// latmV3 is the out-of-band StreamMuxConfig vector V3: same ASC as V1 but
// numSubFrames 1 (two access units per AudioMuxElement).
var latmV3 = []byte{0x41, 0x00, 0x24, 0x20, 0x3F, 0xC0}

// latmV3Payload is the AudioMuxElement paired with V3: two subframes,
// PayloadLengthInfo 02 / payload 11 22, PayloadLengthInfo 03 / payload 33 44 55.
var latmV3Payload = []byte{0x02, 0x11, 0x22, 0x03, 0x33, 0x44, 0x55}

// latmV4 is the in-band AudioMuxElement vector V4: useSameStreamMux 0, an
// inline StreamMuxConfig equal to V1, PayloadLengthInfo 03, payload AA BB CC.
// Decodes to ASC 12 10 and one AU AA BB CC.
var latmV4 = []byte{0x20, 0x00, 0x12, 0x10, 0x1F, 0xE0, 0x1D, 0x55, 0xDE, 0x60}

// latmV5 is the in-band AudioMuxElement vector V5 paired with V4:
// useSameStreamMux 1, reusing V4's retained StreamMuxConfig.
var latmV5 = []byte{0x81, 0xD5, 0x5D, 0xE6, 0x00}

// latmASC is the AudioSpecificConfig both V1 and V4 resolve to.
var latmASC = []byte{0x12, 0x10}

func TestNewTrackLATMOutOfBandDelivery(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	if tr.latm == nil {
		t.Fatal("latm depacketizer is nil")
	}
	tr.baseSet.Store(true)

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 1000, Marker: true}, Payload: latmV2}
	var frames []audiostream.Frame
	tr.deliver(pkt, rtp.Update{Timestamp: 1000, Gap: 2}, time.Unix(1, 0), func(f audiostream.Frame) {
		frames = append(frames, copyFrame(&f))
	})
	if len(frames) != 1 {
		t.Fatalf("delivered %d frames, want 1", len(frames))
	}
	want := []byte{0xAA, 0xBB, 0xCC}
	if !bytes.Equal(frames[0].Data, want) {
		t.Errorf("Data = % x, want % x", frames[0].Data, want)
	}
	if frames[0].SeqGap != 2 {
		t.Errorf("SeqGap = %d, want 2", frames[0].SeqGap)
	}
	if frames[0].RTPTime != 1000 {
		t.Errorf("RTPTime = %d, want 1000", frames[0].RTPTime)
	}
}

// TestNewTrackLATMMultiSubframeOffsets covers the multi-subframe
// placement in deliverLATM's PTS computation, mirroring
// TestDeliverAACMultipleAUs.
func TestNewTrackLATMMultiSubframeOffsets(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{StreamMuxConfig: latmV3, MuxConfigPresent: false},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	tr.baseTS = 5000
	tr.baseSet.Store(true)

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 5000, Marker: true}, Payload: latmV3Payload}
	var frames []audiostream.Frame
	tr.deliver(pkt, rtp.Update{Timestamp: 5000}, time.Unix(1, 0), func(f audiostream.Frame) {
		frames = append(frames, copyFrame(&f))
	})
	if len(frames) != 2 {
		t.Fatalf("delivered %d frames, want 2", len(frames))
	}
	if want := []byte{0x11, 0x22}; !bytes.Equal(frames[0].Data, want) {
		t.Errorf("frame 0 Data = % x, want % x", frames[0].Data, want)
	}
	if want := []byte{0x33, 0x44, 0x55}; !bytes.Equal(frames[1].Data, want) {
		t.Errorf("frame 1 Data = % x, want % x", frames[1].Data, want)
	}
	if frames[0].PTS != 0 {
		t.Errorf("frame 0 PTS = %v, want 0", frames[0].PTS)
	}
	// The second AU starts after 1024 ticks at 44100 Hz.
	wantPTS := time.Duration(1024) * time.Second / 44100
	if frames[1].PTS != wantPTS {
		t.Errorf("frame 1 PTS = %v, want %v", frames[1].PTS, wantPTS)
	}
}

func TestDeliverLATMMalformed(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	tr.baseSet.Store(true)

	// An empty payload is truncated before the PayloadLengthInfo byte.
	pkt := rtp.Packet{Header: rtp.Header{Marker: true}, Payload: []byte{}}
	n := 0
	tr.deliver(pkt, rtp.Update{}, time.Unix(1, 0), func(audiostream.Frame) { n++ })
	if n != 0 {
		t.Errorf("delivered %d frames for a malformed LATM packet, want 0", n)
	}
	if tr.malformed.Load() != 1 {
		t.Errorf("malformed = %d, want 1", tr.malformed.Load())
	}
}

// TestNewTrackInvalidLATMConfigFallsBackToRaw covers an out-of-band track
// whose StreamMuxConfig is empty, which latm.New rejects; newTrack must
// degrade to raw delivery rather than failing Setup.
func TestNewTrackInvalidLATMConfigFallsBackToRaw(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec: audiostream.CodecMP4ALATM{MuxConfigPresent: false, StreamMuxConfig: nil},
		media: audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverRaw {
		t.Errorf("kind = %d, want deliverRaw for an invalid LATM config", tr.kind)
	}
	if tr.latm != nil {
		t.Error("latm depacketizer must be nil when the config is invalid")
	}
}

// TestConfigureLATMReusesDescribeDepacketizer proves the out-of-band
// double-parse fix: when Describe already parsed the StreamMuxConfig and
// stashed the depacketizer on the describedTrack (latmResolved true), newTrack
// adopts that exact instance rather than building a second one. Pointer
// identity is the proof of reuse, and the ASC snapshot is still seeded.
func TestConfigureLATMReusesDescribeDepacketizer(t *testing.T) {
	t.Parallel()
	dp, err := latm.New(latm.Config{MuxConfigPresent: false, StreamMuxConfig: latmV1})
	if err != nil {
		t.Fatalf("latm.New: %v", err)
	}
	desc := describedTrack{
		codec:        audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		clockRate:    44100,
		media:        audiostream.MediaAudio,
		latmDepack:   dp,
		latmResolved: true,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	if tr.latm != dp {
		t.Error("latm depacketizer was rebuilt; want the Describe-parsed instance reused")
	}
	if !bytes.Equal(tr.latmASC, latmASC) {
		t.Errorf("latmASC = % x, want % x seeded from the reused depacketizer", tr.latmASC, latmASC)
	}
}

// TestConfigureLATMResolvedFailureFallsBackToRaw covers the resolved-but-failed
// path: Describe ran the out-of-band parse and it failed (latmResolved true,
// latmDepack nil), so newTrack falls back to raw delivery without re-parsing.
// The StreamMuxConfig here is a VALID config (latmV1) on purpose: because it
// would parse if re-read, a regression that dropped the alreadyResolved guard
// and re-called latm.New would build a depacketizer and yield deliverLATM, which
// tr.kind != deliverRaw then catches. The correct path never reads it and stays
// raw because latmDepack is nil.
func TestConfigureLATMResolvedFailureFallsBackToRaw(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec:        audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		clockRate:    44100,
		media:        audiostream.MediaAudio,
		latmResolved: true,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverRaw {
		t.Fatalf("kind = %d, want deliverRaw", tr.kind)
	}
	if tr.latm != nil {
		t.Error("latm depacketizer is non-nil; want raw fallback with no depacketizer")
	}
}

// TestNewTrackLATMNonAudioFallsBackToRaw mirrors
// TestNewTrackNonAudioFallsBackToRaw for LATM: the media check runs before
// codec dispatch, so a video section that happens to advertise MP4A-LATM
// never reaches the LATM depacketizer.
func TestNewTrackLATMNonAudioFallsBackToRaw(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec: audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		media: audiostream.MediaVideo,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverRaw {
		t.Errorf("kind = %d, want deliverRaw for a non-audio track", tr.kind)
	}
	if tr.latm != nil {
		t.Error("a non-audio track must not get a LATM depacketizer")
	}
}

// newInBandLATMTrack builds a track configured for in-band MP4A-LATM
// (MuxConfigPresent true, no StreamMuxConfig), matching a camera that never
// puts config= in its fmtp.
func newInBandLATMTrack(t *testing.T) *track {
	t.Helper()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{MuxConfigPresent: true},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	if tr.latm == nil {
		t.Fatal("latm depacketizer is nil")
	}
	tr.baseSet.Store(true)
	return tr
}

// Event kinds codecUpdateRecording records, named constants rather than
// inline literals since goconst flags the repeated string otherwise.
const (
	latmEventUpdate = "update"
	latmEventFrame  = "frame"
)

// codecUpdateRecording captures both the OnCodecUpdate and OnFrame callbacks
// in firing order, so a test can assert the documented ordering guarantee.
type codecUpdateRecording struct {
	events []string
	ascs   [][]byte
}

func (r *codecUpdateRecording) onCodecUpdate(u audiostream.CodecUpdate) {
	r.events = append(r.events, latmEventUpdate)
	c, _ := u.Codec.(audiostream.CodecMP4ALATM)
	r.ascs = append(r.ascs, bytes.Clone(c.AudioSpecificConfig))
}

func (r *codecUpdateRecording) onFrame(audiostream.Frame) {
	r.events = append(r.events, latmEventFrame)
}

// TestDeliverLATMOnCodecUpdateFiresBeforeFirstFrame covers the primary
// ordering guarantee: an in-band track fed the V4 packet (which carries the
// config inline) fires OnCodecUpdate exactly once, with the resolved ASC,
// strictly before the OnFrame call for the first AU decoded under that
// config.
func TestDeliverLATMOnCodecUpdateFiresBeforeFirstFrame(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)
	var rec codecUpdateRecording

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	if len(rec.events) != 2 || rec.events[0] != latmEventUpdate || rec.events[1] != latmEventFrame {
		t.Fatalf("events = %v, want [update frame]", rec.events)
	}
	if len(rec.ascs) != 1 || !bytes.Equal(rec.ascs[0], latmASC) {
		t.Errorf("OnCodecUpdate ASC = % x, want % x", rec.ascs, latmASC)
	}
}

// A config that arrives with the first part of a split element is reported with the unit
// that uses it, and not at all when the rest of the element never comes.
func TestDeliverLATMOnCodecUpdateSplitElement(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)
	var rec codecUpdateRecording
	send := func(payload []byte, marker bool, ts uint32) {
		tr.deliverLATM(rtp.Packet{Header: rtp.Header{Timestamp: ts, Marker: marker}, Payload: payload},
			rtp.Update{Timestamp: uint64(ts)}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)
	}
	send(latmV4[:7], false, 0)
	if len(rec.events) != 0 {
		t.Fatalf("events = %v ahead of the unit, want none", rec.events)
	}
	tr.resetDepacketizer(false) // the second part is lost
	send(latmV4[:7], false, 1024)
	send(latmV4[7:], true, 1024)
	if want := []string{latmEventUpdate, latmEventFrame}; !slices.Equal(rec.events, want) {
		t.Errorf("events = %v, want %v", rec.events, want)
	}
}

// TestDeliverLATMOnCodecUpdateCarriesTrackID locks in that deliverLATM stamps
// the resolved update with the track's own id. The other LATM tests build
// id-0 tracks, so a TrackID accidentally wired to a constant would pass them
// silently; this one uses a non-zero id so a mis-stamped CodecUpdate.TrackID
// fails. onFrame is nil because OnCodecUpdate fires before the frame loop.
func TestDeliverLATMOnCodecUpdateCarriesTrackID(t *testing.T) {
	t.Parallel()
	const trackID = 7
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{MuxConfigPresent: true},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(trackID, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}

	var got audiostream.CodecUpdate
	fired := 0
	onCodecUpdate := func(u audiostream.CodecUpdate) {
		fired++
		got = u
	}
	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), nil, onCodecUpdate)

	if fired != 1 {
		t.Fatalf("OnCodecUpdate fired %d times, want 1", fired)
	}
	if got.TrackID != trackID {
		t.Errorf("CodecUpdate.TrackID = %d, want %d", got.TrackID, trackID)
	}
	if _, ok := got.Codec.(audiostream.CodecMP4ALATM); !ok {
		t.Errorf("CodecUpdate.Codec type = %T, want CodecMP4ALATM", got.Codec)
	}
}

// TestDeliverLATMOnCodecUpdateReuseDoesNotRefire covers useSameStreamMux
// reuse: feeding V5 after V4 must not fire OnCodecUpdate a second time,
// because the resolved config did not change.
func TestDeliverLATMOnCodecUpdateReuseDoesNotRefire(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)
	var rec codecUpdateRecording

	pkt4 := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt4, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	pkt5 := rtp.Packet{Header: rtp.Header{Timestamp: 1024, Marker: true}, Payload: latmV5}
	tr.deliverLATM(pkt5, rtp.Update{Timestamp: 1024}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	updates := 0
	for _, e := range rec.events {
		if e == latmEventUpdate {
			updates++
		}
	}
	if updates != 1 {
		t.Errorf("OnCodecUpdate fired %d times across V4+V5, want 1", updates)
	}
}

// TestDeliverLATMOnCodecUpdateOutOfBandNeverFires covers the out-of-band
// suppression: newTrack seeds tr.latmASC from the config already known at
// Setup, so a track built out-of-band never fires OnCodecUpdate, matching the
// documented contract (the ASC was already on the Track from Describe).
func TestDeliverLATMOnCodecUpdateOutOfBandNeverFires(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	tr.baseSet.Store(true)
	var rec codecUpdateRecording

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV2}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)
	// Deliver a second packet too, so the assertion covers steady-state
	// delivery, not just the first packet.
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	for _, e := range rec.events {
		if e == latmEventUpdate {
			t.Fatalf("OnCodecUpdate fired for an out-of-band track: events = %v", rec.events)
		}
	}
}

// TestDeliverLATMNilOnCodecUpdateSafe covers the same in-band flow with a nil
// OnCodecUpdate: frames deliver normally and nothing panics.
func TestDeliverLATMNilOnCodecUpdateSafe(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)
	var frames []audiostream.Frame

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), func(f audiostream.Frame) {
		frames = append(frames, copyFrame(&f))
	}, nil)

	if len(frames) != 1 {
		t.Fatalf("delivered %d frames, want 1", len(frames))
	}
	if want := []byte{0xAA, 0xBB, 0xCC}; !bytes.Equal(frames[0].Data, want) {
		t.Errorf("Data = % x, want % x", frames[0].Data, want)
	}
}

// TestResetDepacketizerClearsLATMState covers the SSRC-reset path: resetting
// an in-band LATM track with no config= in the SDP also clears the reader-owned
// ASC snapshot, so a subsequent resolution re-announces via OnCodecUpdate.
func TestResetDepacketizerClearsLATMState(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)
	var rec codecUpdateRecording

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)
	if tr.latmASC == nil {
		t.Fatal("latmASC not seeded after the first in-band resolution")
	}

	tr.resetDepacketizer(true)
	if tr.latmASC != nil {
		t.Errorf("latmASC = % x after resetDepacketizer, want nil", tr.latmASC)
	}
}

// TestResetDepacketizerLATMOutOfBandNeverRefires is the regression test for the
// bug resetDepacketizer previously had: it cleared tr.latmASC unconditionally
// on every SSRC reset, but latm.Depacketizer.Reset is a no-op for an
// out-of-band config (the ASC is fixed for the session, not learned from the
// stream), so the next packet's unchanged ASC compared against a just-cleared
// nil snapshot looked like a change and fired a spurious OnCodecUpdate with
// the wrong MuxConfigPresent:true. The snapshot must survive the reset
// while the depacketizer still has a config, so an out-of-band track never
// refires, across any number of resets and deliveries.
func TestResetDepacketizerLATMOutOfBandNeverRefires(t *testing.T) {
	t.Parallel()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{StreamMuxConfig: latmV1, MuxConfigPresent: false},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	tr.baseSet.Store(true)
	var rec codecUpdateRecording

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV2}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	tr.resetDepacketizer(true)
	if !bytes.Equal(tr.latmASC, latmASC) {
		t.Fatalf("latmASC = % x after resetDepacketizer, want the out-of-band ASC % x to survive", tr.latmASC, latmASC)
	}

	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	for _, e := range rec.events {
		if e == latmEventUpdate {
			t.Fatalf("OnCodecUpdate fired for an out-of-band track after an SSRC reset: events = %v", rec.events)
		}
	}
}

// TestResetDepacketizerInBandConfigSurvivesGap is the regression test for the
// gap-vs-SSRC bug: a sequence gap must NOT drop an in-band LATM track's retained
// StreamMuxConfig, only a half-received element. A sender that transmits the config once
// (useSameStreamMux 0, V4) and thereafter reuses it (useSameStreamMux 1, V5)
// must keep decoding after a lost packet. Before the fix resetDepacketizer reset
// the LATM depacketizer on every gap, so the V5 packet went permanently
// ErrNoConfig. resetDepacketizer(false) is the gap path.
func TestResetDepacketizerInBandConfigSurvivesGap(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)

	// V4 carries the StreamMuxConfig inline (useSameStreamMux 0) and resolves it.
	pkt4 := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	n := 0
	tr.deliverLATM(pkt4, rtp.Update{Timestamp: 0}, time.Unix(1, 0), func(audiostream.Frame) { n++ }, nil)
	if n != 1 {
		t.Fatalf("V4 delivered %d frames, want 1", n)
	}

	// A sequence gap. AAC would reset its reassembly here, but LATM's retained
	// config must survive.
	tr.resetDepacketizer(false)

	// V5 reuses the retained config (useSameStreamMux 1). It must still decode
	// one AU and not be counted malformed.
	before := tr.malformed.Load()
	pkt5 := rtp.Packet{Header: rtp.Header{Timestamp: 1024, Marker: true}, Payload: latmV5}
	n = 0
	tr.deliverLATM(pkt5, rtp.Update{Timestamp: 1024}, time.Unix(1, 0), func(audiostream.Frame) { n++ }, nil)
	if n != 1 {
		t.Fatalf("V5 delivered %d frames after a gap, want 1 (config must survive the gap)", n)
	}
	if got := tr.malformed.Load(); got != before {
		t.Errorf("malformed = %d after V5, want %d (a lost config would make V5 ErrNoConfig)", got, before)
	}
}

// TestResetDepacketizerInBandConfigClearedOnSSRCChange is the paired assertion:
// resetDepacketizer(true) (the SSRC-change path) DOES clear an in-band track's
// retained config, because a new source may use a different one. The V5 reuse
// packet must then fail (ErrNoConfig), delivering nothing and counting one
// malformed, until a config-bearing packet re-announces.
func TestResetDepacketizerInBandConfigClearedOnSSRCChange(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)

	pkt4 := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt4, rtp.Update{Timestamp: 0}, time.Unix(1, 0), func(audiostream.Frame) {}, nil)

	// An SSRC change: a new source that may carry a different config, so the
	// retained one is cleared.
	tr.resetDepacketizer(true)

	before := tr.malformed.Load()
	pkt5 := rtp.Packet{Header: rtp.Header{Timestamp: 1024, Marker: true}, Payload: latmV5}
	n := 0
	tr.deliverLATM(pkt5, rtp.Update{Timestamp: 1024}, time.Unix(1, 0), func(audiostream.Frame) { n++ }, nil)
	if n != 0 {
		t.Fatalf("V5 delivered %d frames after an SSRC change, want 0 (config must be cleared)", n)
	}
	if got := tr.malformed.Load(); got != before+1 {
		t.Errorf("malformed = %d after V5, want %d (cleared config -> ErrNoConfig)", got, before+1)
	}
}

// TestDeliverLATMSeqGapCarriesAfterMalformed is the LATM half of issue #103: a loss
// on a malformed packet must retain its gap and drain it onto the
// next good frame instead of vanishing. A plain gap in between must not wipe it.
func TestDeliverLATMSeqGapCarriesAfterMalformed(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)

	// V4 carries the config inline and resolves it, delivering one frame.
	pkt4 := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt4, rtp.Update{Timestamp: 0}, time.Unix(1, 0), func(audiostream.Frame) {}, nil)

	// A malformed packet (empty payload, truncated before the PayloadLengthInfo)
	// carrying a gap of 1 delivers no frame but must retain the pending gap.
	before := tr.malformed.Load()
	bad := rtp.Packet{Header: rtp.Header{Timestamp: 512, Marker: true}, Payload: []byte{}}
	n := 0
	tr.deliverLATM(bad, rtp.Update{Timestamp: 512, Gap: 1}, time.Unix(1, 0), func(audiostream.Frame) { n++ }, nil)
	if n != 0 || tr.malformed.Load() != before+1 {
		t.Fatalf("malformed LATM: frames=%d malformed=%d, want 0 and %d", n, tr.malformed.Load(), before+1)
	}

	// A plain gap between the packets must not clear the retained gap; the config
	// must also survive it (the existing invariant).
	tr.resetDepacketizer(false)

	// V5 reuses the retained config and completes one AU, which must carry the
	// gap that was stranded on the malformed packet.
	pkt5 := rtp.Packet{Header: rtp.Header{Timestamp: 1024, Marker: true}, Payload: latmV5}
	var got audiostream.Frame
	m := 0
	tr.deliverLATM(pkt5, rtp.Update{Timestamp: 1024, Gap: 0}, time.Unix(1, 0), func(f audiostream.Frame) {
		got = f
		m++
	}, nil)
	if m != 1 {
		t.Fatalf("V5 delivered %d frames, want 1 (config must survive the gap)", m)
	}
	if got.SeqGap != 1 {
		t.Errorf("SeqGap = %d, want 1 (a gap on a malformed LATM packet must drain onto the next frame)", got.SeqGap)
	}
}

// TestDeliverLATMSSRCResetClearsPendingGap is the LATM analog of the AAC SSRC
// test: an SSRC reset drops a pending gap from the old sequence space. The
// recovery packet re-announces the config inline (V4) because the reset also
// clears the retained in-band config.
func TestDeliverLATMSSRCResetClearsPendingGap(t *testing.T) {
	t.Parallel()
	tr := newInBandLATMTrack(t)

	// Resolve the config, then strand a gap of 2 on a malformed packet.
	pkt4 := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV4}
	tr.deliverLATM(pkt4, rtp.Update{Timestamp: 0}, time.Unix(1, 0), func(audiostream.Frame) {}, nil)
	bad := rtp.Packet{Header: rtp.Header{Timestamp: 512, Marker: true}, Payload: []byte{}}
	tr.deliverLATM(bad, rtp.Update{Timestamp: 512, Gap: 2}, time.Unix(1, 0), func(audiostream.Frame) {}, nil)

	// The SSRC-reset path clears both the retained config and the pending gap.
	tr.resetDepacketizer(true)

	// A fresh config-bearing packet (V4) re-announces the config and delivers a
	// frame whose SeqGap must be 0: the old source's gap must not carry over.
	reannounce := rtp.Packet{Header: rtp.Header{Timestamp: 2048, Marker: true}, Payload: latmV4}
	var got audiostream.Frame
	n := 0
	tr.deliverLATM(reannounce, rtp.Update{Timestamp: 2048, Gap: 0}, time.Unix(1, 0), func(f audiostream.Frame) {
		got = f
		n++
	}, nil)
	if n != 1 {
		t.Fatalf("recovery packet delivered %d frames, want 1", n)
	}
	if got.SeqGap != 0 {
		t.Errorf("SeqGap = %d, want 0 (a gap from the old source must not carry across an SSRC reset)", got.SeqGap)
	}
}

// newSeededInBandLATMTrack builds a track configured for in-band MP4A-LATM
// whose SDP carried a config= (an RFC 3016 seed): MuxConfigPresent true WITH a
// StreamMuxConfig. It matches a camera that advertises config= alongside
// cpresent=1 and then reuses it in-band via useSameStreamMux=1.
func newSeededInBandLATMTrack(t *testing.T) *track {
	t.Helper()
	desc := describedTrack{
		codec:     audiostream.CodecMP4ALATM{MuxConfigPresent: true, StreamMuxConfig: latmV1},
		clockRate: 44100,
		media:     audiostream.MediaAudio,
	}
	tr := newTrack(0, desc, SetupOptions{}, 1, nil)
	if tr.kind != deliverLATM {
		t.Fatalf("kind = %d, want deliverLATM", tr.kind)
	}
	if tr.latm == nil {
		t.Fatal("latm depacketizer is nil")
	}
	tr.baseSet.Store(true)
	return tr
}

// TestNewTrackLATMInBandSeedFromConfig covers the Setup wiring for issue #83's
// config= seed: an in-band track whose SDP carried config= gets the seed ASC at
// Setup (like an out-of-band track), and a first useSameStreamMux=1 packet
// (latmV5) decodes immediately instead of stalling with ErrNoConfig.
func TestNewTrackLATMInBandSeedFromConfig(t *testing.T) {
	t.Parallel()
	tr := newSeededInBandLATMTrack(t)
	if !bytes.Equal(tr.latmASC, latmASC) {
		t.Fatalf("latmASC = % x, want % x seeded at Setup from config=", tr.latmASC, latmASC)
	}

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV5}
	var frames []audiostream.Frame
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), func(f audiostream.Frame) {
		frames = append(frames, copyFrame(&f))
	}, nil)
	if len(frames) != 1 {
		t.Fatalf("first useSameStreamMux=1 packet delivered %d frames, want 1", len(frames))
	}
	if want := []byte{0xAA, 0xBB, 0xCC}; !bytes.Equal(frames[0].Data, want) {
		t.Errorf("Data = % x, want % x", frames[0].Data, want)
	}
	if tr.malformed.Load() != 0 {
		t.Errorf("malformed = %d, want 0 (the seed lets the reuse packet decode)", tr.malformed.Load())
	}
}

// TestDeliverLATMInBandSeedNoCodecUpdate covers OnCodecUpdate suppression for a
// seeded in-band track: the seed ASC is known at Setup, so a reused-config
// packet reports no change and never fires OnCodecUpdate, matching the
// out-of-band contract.
func TestDeliverLATMInBandSeedNoCodecUpdate(t *testing.T) {
	t.Parallel()
	tr := newSeededInBandLATMTrack(t)
	var rec codecUpdateRecording

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV5}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)
	// A second packet too, so the assertion covers steady state, not just the first.
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	for _, e := range rec.events {
		if e == latmEventUpdate {
			t.Fatalf("OnCodecUpdate fired for a seeded in-band track: events = %v", rec.events)
		}
	}
	if len(rec.events) == 0 {
		t.Fatal("no frames delivered from the seeded in-band track")
	}
}

// TestResetDepacketizerInBandSeedSurvivesSSRCChange is the seeded counterpart to
// TestResetDepacketizerInBandConfigClearedOnSSRCChange: a config= seed is a
// persistent baseline, so an SSRC reset re-establishes it and a following
// useSameStreamMux=1 packet keeps decoding, with no spurious OnCodecUpdate.
func TestResetDepacketizerInBandSeedSurvivesSSRCChange(t *testing.T) {
	t.Parallel()
	tr := newSeededInBandLATMTrack(t)
	var rec codecUpdateRecording

	pkt := rtp.Packet{Header: rtp.Header{Timestamp: 0, Marker: true}, Payload: latmV5}
	tr.deliverLATM(pkt, rtp.Update{Timestamp: 0}, time.Unix(1, 0), rec.onFrame, rec.onCodecUpdate)

	// An SSRC change: resetDepacketizer(true) clears a seedless config, but a
	// config= seed is re-established, so the retained ASC survives.
	tr.resetDepacketizer(true)
	if !bytes.Equal(tr.latmASC, latmASC) {
		t.Fatalf("latmASC = % x after an SSRC reset, want the seed % x to survive", tr.latmASC, latmASC)
	}

	before := tr.malformed.Load()
	pkt2 := rtp.Packet{Header: rtp.Header{Timestamp: 1024, Marker: true}, Payload: latmV5}
	n := 0
	tr.deliverLATM(pkt2, rtp.Update{Timestamp: 1024}, time.Unix(1, 0), func(audiostream.Frame) { n++ }, rec.onCodecUpdate)
	if n != 1 {
		t.Fatalf("useSameStreamMux=1 packet after an SSRC reset delivered %d frames, want 1 (seed must survive)", n)
	}
	if got := tr.malformed.Load(); got != before {
		t.Errorf("malformed = %d after the reset packet, want %d", got, before)
	}
	for _, e := range rec.events {
		if e == latmEventUpdate {
			t.Fatalf("OnCodecUpdate fired for a seeded in-band track across an SSRC reset: events = %v", rec.events)
		}
	}
}

// An access unit split over two packets keeps its place in the stream: it carries the loss
// from ahead of its first packet and the timestamp both share. When the first packet is
// lost, the second counts as malformed and the time of the unit as missing.
func TestLATMSplitElement(t *testing.T) {
	t.Parallel()
	const ticks, au = 1024, 21333333 * time.Nanosecond // at 48 kHz
	tr := trackFromMedia(t, latmMedia("48000/2", "400023203fc0"))
	var got []audiostream.Frame
	c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) { got = append(got, copyFrame(&f)) }}}
	want := bytes.Repeat([]byte{0xA5, 0x5A, 0xC3}, 500)
	element := slices.Concat(bytes.Repeat([]byte{255}, 5), []byte{1500 - 5*255}, want)

	// Every element is two packets. lose names the ones that do not arrive.
	seq := uint16(0)
	send := func(unit uint32, lose ...int) {
		got = got[:0]
		for i, payload := range [][]byte{element[:1000], element[1000:]} {
			seq++
			if !slices.Contains(lose, i) {
				c.process(tr, rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: i == 1, PayloadType: 97, SequenceNumber: seq, Timestamp: unit * ticks, SSRC: 1},
					Payload: payload,
				}, time.Unix(1, 0))
			}
		}
	}
	unit := uint32(0)
	for ; unit < 60; unit++ { // more than the second after which the gaps are measured
		send(unit)
		if len(got) != 1 || !bytes.Equal(got[0].Data, want) {
			t.Fatalf("unit %d: delivered %d frames, want the unit whole", unit, len(got))
		}
	}
	for _, lose := range []int{0, 1} {
		send(unit, lose)
		if len(got) != 0 {
			t.Fatalf("packet %d lost: delivered %d frames, want 0", lose, len(got))
		}
		send(unit + 1)
		if len(got) != 1 || !bytes.Equal(got[0].Data, want) {
			t.Fatalf("after packet %d was lost: delivered %d frames, want the unit whole", lose, len(got))
		}
		f := got[0]
		if f.SeqGap != 1 || f.MediaGap.Round(time.Microsecond) != au.Round(time.Microsecond) || f.PTS != tr.ptsOf(uint64(unit+1)*ticks) {
			t.Errorf("after packet %d was lost: SeqGap = %d, MediaGap = %v, PTS = %v, want 1, %v, %v", lose, f.SeqGap, f.MediaGap, f.PTS, au, tr.ptsOf(uint64(unit+1)*ticks))
		}
		unit += 2
	}
	if n := tr.malformed.Load(); n != 1 {
		t.Errorf("malformed = %d, want 1, for the packet whose first half was lost", n)
	}
}

// Over TCP a repeated or late packet gets as far as the depacketizer. It is not the
// next part of a unit split over two packets, so nothing false is put together with it.
func TestSplitUnitRepeatedPacket(t *testing.T) {
	t.Parallel()
	unit := func(n int) []byte {
		b := make([]byte, 1500)
		_, _ = rand.NewChaCha8([32]byte{byte(n)}).Read(b)
		b[0], b[1] = 0xFF, 0xF8 // a FLAC frame begins with these
		return b
	}
	element := func(n int) []byte {
		return slices.Concat(bytes.Repeat([]byte{255}, 5), []byte{1500 - 5*255}, unit(n))
	}
	flacTrack := func() *track {
		tr := newFLACTrack()
		tr.sdpPayloadType = 97
		return tr
	}
	latmTrack := func() *track { return trackFromMedia(t, latmMedia("48000/2", "400023203fc0")) }
	inOrder := func(n int) uint16 { return uint16(n) }
	for _, tc := range []struct {
		name      string
		track     *track
		packet    func(int) []byte
		seq       func(int) uint16
		order     []int // of arrival; unit n is in the packets 2n and 2n+1
		want      []int // the units delivered
		malformed uint64
	}{
		{"FLAC, first one repeated", flacTrack(), unit, inOrder, []int{0, 0, 1, 2, 3}, []int{0, 1}, 0},
		{"first one repeated", latmTrack(), element, inOrder, []int{0, 0, 1, 2, 3}, []int{0, 1}, 0},
		{"last one repeated", latmTrack(), element, inOrder, []int{0, 1, 1, 2, 3}, []int{0, 1}, 1},
		{"late behind its own unit", latmTrack(), element, inOrder, []int{0, 1, 3, 2, 4, 5}, []int{0, 2}, 1},
		{"late within the next unit", latmTrack(), element, inOrder, []int{0, 2, 1, 3, 4, 5}, []int{2}, 2},
		{"sequence numbers start over a little behind", latmTrack(), element,
			func(n int) uint16 {
				if n >= 4 {
					return uint16(n)
				}
				return uint16(n) + 50
			}, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, []int{0, 1, 2, 3, 4}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got, want [][]byte
			c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) { got = append(got, bytes.Clone(f.Data)) }}}
			for _, n := range tc.order {
				half := tc.packet(n / 2)[:1000]
				if n%2 == 1 {
					half = tc.packet(n / 2)[1000:]
				}
				c.process(tc.track, rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: n%2 == 1, PayloadType: 97, SequenceNumber: tc.seq(n), Timestamp: uint32(n/2) * 1024, SSRC: 1},
					Payload: half,
				}, time.Unix(1, 0))
			}
			for _, n := range tc.want {
				want = append(want, unit(n))
			}
			if !slices.EqualFunc(got, want, bytes.Equal) {
				t.Errorf("delivered %d frames, want the %d units that arrived whole", len(got), len(want))
			}
			if n := tc.track.malformed.Load(); n != tc.malformed {
				t.Errorf("malformed = %d, want %d", n, tc.malformed)
			}
		})
	}
}
