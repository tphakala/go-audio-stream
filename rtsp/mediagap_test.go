package rtsp

import (
	"bytes"
	"encoding/base64"
	"slices"
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// trackFromMedia sets up the track of an m= section with these attributes, all on
// payload type 97.
func trackFromMedia(t *testing.T, media string) *track {
	t.Helper()
	dr, err := resolveTracks("rtsp://cam/s", &Response{
		Body: []byte("v=0\r\no=- 0 0 IN IP4 0.0.0.0\r\ns=x\r\nt=0 0\r\nm=audio 0 RTP/AVP 97\r\n" + media + "\r\n"),
	}, nil)
	if err != nil {
		t.Fatalf("resolveTracks: %v", err)
	}
	return newTrack(0, dr.described[0], SetupOptions{}, 1, nil)
}

func aacMedia(clock, config string) string {
	return "a=rtpmap:97 MPEG4-GENERIC/" + clock + "\r\na=fmtp:97 mode=AAC-hbr;config=" + config + ";sizelength=13;indexlength=3;indexdeltalength=3"
}

func latmMedia(clock, config string) string {
	return "a=rtpmap:97 MP4A-LATM/" + clock + "\r\na=fmtp:97 cpresent=0;config=" + config
}

// flacFrame4096 is the start of a FLAC frame: 4096 samples at 48 kHz.
var flacFrame4096 = []byte{0xff, 0xf8, 0xca, 0x88, 0x00, 0x9e}

// Every codec goes through the same script, from the SDP to the delivered frame:
// a codec wired with the wrong frame length or unit reports a gap on a contiguous
// stream, or a wrong length for a real one.
func TestMediaGap(t *testing.T) {
	t.Parallel()
	// 128 kbps at 48 kHz, so that a frame is a whole number of 90 kHz ticks.
	mp3At48k := append([]byte{0xFF, 0xFB, 0x94, 0x00}, make([]byte, 380)...)
	mp3Two := mpaRTPPayload(0, bytes.Repeat(mp3At48k, 2))
	opus20ms := []byte{0x78, 1, 2, 3}
	streamInfo := make([]byte, 34)
	copy(streamInfo[10:], []byte{0x0b, 0xb8, 0x02}) // 48 kHz

	for _, tc := range []struct {
		name     string
		media    string // attributes of the m= section, all on payload type 97
		clock    uint32
		ticks    uint32 // length of one packet
		payload  []byte
		rejected []byte // a payload the codec rejects, nil when it rejects none
		frames   int    // per packet
		measured bool
		checked  bool // measured only after a second of matching timestamps
	}{
		{"L16 stereo", "a=rtpmap:97 L16/48000/2", 48000, 480, make([]byte, 4*480), make([]byte, 6), 1, true, false},
		{"PCMA mono", "a=rtpmap:97 PCMA/8000", 8000, 160, make([]byte, 160), nil, 1, true, false},
		{"PCMU stereo", "a=rtpmap:97 PCMU/8000/2", 8000, 160, make([]byte, 2*160), nil, 1, true, false},
		{"G726-32", "a=rtpmap:97 G726-32/8000", 8000, 160, make([]byte, 80), nil, 1, true, false},
		{"Opus", "a=rtpmap:97 opus/48000/2", 48000, 960, opus20ms, []byte{}, 1, true, false},
		{"MP3", "a=rtpmap:97 MPA/90000", 90000, 2 * 2160, mp3Two, []byte{0}, 2, true, false},
		{"AAC-hbr, 960 samples", aacMedia("90000/2", "1314"), 90000, 2 * 3600, buildAUHeaders([]byte{1, 2}, []byte{3, 4}), []byte{0}, 2, true, true},
		{"AAC-hbr without a config", aacMedia("24000/2", ""), 24000, 2 * 1024, buildAUHeaders([]byte{1, 2}, []byte{3, 4}), []byte{0}, 2, false, true},
		{"MP4A-LATM, 960 samples", latmMedia("90000", "410026283fc0"), 90000, 2 * 3600, latmV3Payload, []byte{}, 2, true, true},
		{"FLAC", "a=rtpmap:97 FLAC/48000/2", 48000, 4096, flacFrame4096, []byte{}, 1, true, true},
		{"FLAC, rate in STREAMINFO", "a=rtpmap:97 FLAC/48000/2\r\na=fmtp:97 streaminfo=" + base64.StdEncoding.EncodeToString(streamInfo),
			48000, 4096, []byte{0xff, 0xf8, 0xc0, 0x88, 0x00, 0x19}, []byte{}, 1, true, true},
		{"unknown codec", "a=rtpmap:97 X-UNKNOWN/8000", 8000, 160, make([]byte, 160), nil, 1, false, false},
		{"Opus on a 90 kHz clock", "a=rtpmap:97 opus/90000/2", 90000, 1800, opus20ms, nil, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := trackFromMedia(t, tc.media)
			var got []audiostream.Frame
			c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) { got = append(got, f) }}}

			process := func(seq uint16, ts, ssrc uint32, payload []byte) {
				got = got[:0]
				c.process(tr, rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 97, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc},
					Payload: payload,
				}, time.Unix(1, 0))
			}
			send := func(step string, seq uint16, ts, ssrc uint32, want time.Duration, wantSeqGap int) {
				t.Helper()
				process(seq, ts, ssrc, tc.payload)
				if len(got) != tc.frames {
					t.Fatalf("%s: delivered %d frames, want %d", step, len(got), tc.frames)
				}
				if !tc.measured {
					want = 0
				}
				for i := range got {
					if got[i].MediaGap != want || got[i].SeqGap != wantSeqGap {
						t.Errorf("%s, frame %d: MediaGap = %v, SeqGap = %d, want %v and %d", step, i, got[i].MediaGap, got[i].SeqGap, want, wantSeqGap)
					}
					want, wantSeqGap = 0, 0 // only the first frame of a packet carries the gaps
				}
			}

			// Packets that bring the stream to where a checked codec is measured.
			var lead uint32
			if tc.checked {
				lead = tc.clock/tc.ticks + 2
			}

			ts := -tc.ticks // the second packet starts on the 32-bit wrap
			for i := lead; i > 0; i-- {
				send("leading up to the first", uint16(1-i), ts-i*tc.ticks, 1, 0, 0)
			}
			send("first", 1, ts, 1, 0, 0)
			ts += tc.ticks
			send("contiguous across the wrap", 2, ts, 1, 0, 0)
			ts += tc.ticks + tc.clock/2
			send("500 ms dropped by the sender", 3, ts, 1, 500*time.Millisecond, 0)
			send("the same packet again", 3, ts, 1, 0, 0)
			ts += tc.ticks
			send("contiguous after the duplicate", 4, ts, 1, 0, 0)

			// The sender restarts its sequence numbers but not its timestamps. These
			// frames are delivered, so the packet that catches up misses nothing.
			for seq := range uint16(4) {
				ts += tc.ticks
				send("restarted sequence numbers", seq+1, ts, 1, 0, 0)
			}

			packet := time.Duration(tc.ticks) * time.Second / time.Duration(tc.clock)
			// The span of a packet that delivered nothing is missing, whether its
			// payload was rejected or the sender never sent it.
			ts += tc.ticks
			seq := uint16(5)
			if tc.rejected != nil {
				process(seq, ts, 1, tc.rejected)
				if len(got) != 0 {
					t.Fatalf("rejected payload delivered %d frames, want 0", len(got))
				}
				seq++
			}
			ts += tc.ticks
			send("after a packet without a frame", seq, ts, 1, packet, 0)
			seq += 2
			ts += 2 * tc.ticks
			send("after a lost packet", seq, ts, 1, packet, 1)

			ts += 3 * tc.clock
			seq = 100
			send("new SSRC", seq, ts, 2, 0, 0)
			contiguous := func(packets uint32) {
				for range packets {
					seq++
					ts += tc.ticks
					send("contiguous after the new SSRC", seq, ts, 2, 0, 0)
				}
			}
			if tc.checked {
				// The new source has to confirm the length itself.
				contiguous(lead * 3 / 4)
				seq++
				ts += tc.ticks + tc.clock/2
				send("500 ms dropped within a second of the new SSRC", seq, ts, 2, 0, 0)
				contiguous(lead)
			}
			// Only a hole tells whether measuring moved on to the new source: against
			// the old position its frames just look early.
			ts += tc.ticks + tc.clock/2
			send("500 ms dropped after the new SSRC", seq+1, ts, 2, 500*time.Millisecond, 0)

			// The sequence numbers start over further back than a late packet can be.
			ts += tc.ticks + tc.clock/2
			send("500 ms dropped at a restart", 65000, ts, 2, 500*time.Millisecond, 0)
			ts += tc.ticks
			send("second packet after the restart", 65001, ts, 2, 0, 0)
			ts += 2 * tc.ticks
			send("after a packet lost since the restart", 65003, ts, 2, packet, 1)
		})
	}
}

// The later access units of a packet start where the ones before them end, whatever
// the RTP clock.
func TestAccessUnitPTS(t *testing.T) {
	t.Parallel()
	aac := buildAUHeaders([]byte{1, 2}, []byte{3, 4})
	const frame24k = 42666666 * time.Nanosecond // 1024 samples at 24 kHz
	for _, tc := range []struct {
		name, media string
		payload     []byte
		want        time.Duration // PTS of the second access unit
	}{
		{"AAC", aacMedia("24000/2", "1310"), aac, frame24k},
		{"AAC on twice the core rate", aacMedia("48000/2", "131056e598"), aac, frame24k},
		{"AAC on a 90 kHz clock", aacMedia("90000/2", "1310"), aac, frame24k},
		{"AAC-LD", aacMedia("48000/2", "b99100"), aac, 10666666 * time.Nanosecond},
		{"AAC on a clock its rate cannot go with", aacMedia("8000/1", "1408"), aac, 128 * time.Millisecond},
		{"AAC without a config", aacMedia("16000/1", ""), aac, 64 * time.Millisecond},
		{"MP4A-LATM on a 90 kHz clock", latmMedia("90000", "410026203fc0"), latmV3Payload, frame24k},
		{"MP4A-LATM, 960 samples", latmMedia("90000", "410026283fc0"), latmV3Payload, 40 * time.Millisecond},
		{"MP4A-LATM on a clock its rate cannot go with", latmMedia("8000", "410026203fc0"), latmV3Payload, 128 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := trackFromMedia(t, tc.media)
			var pts []time.Duration
			c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) { pts = append(pts, f.PTS) }}}
			c.process(tr, rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 97, SequenceNumber: 1, SSRC: 1},
				Payload: tc.payload,
			}, time.Unix(1, 0))
			if want := []time.Duration{0, tc.want}; !slices.Equal(pts, want) {
				t.Errorf("PTS = %v, want %v", pts, want)
			}
		})
	}
}

// These streams declare a frame length that agrees with the RTP clock and is wrong.
// None of their timestamps may be taken for a gap.
func TestMediaGapNeedsMatchingTimestamps(t *testing.T) {
	t.Parallel()
	au := []byte{1, 2}
	for _, tc := range []struct {
		name, media string
		step        uint32
		payload     []byte
	}{
		{"HE-AAC copied to MP4A-LATM by FFmpeg", latmMedia("48000/2", "400023203fc0"), 2048, latmV2},
		{"HE-AAC through MediaMTX", aacMedia("24000/2", "1310"), 5 * 2048, buildAUHeaders(au, au, au, au, au)},
		{"FLAC", "a=rtpmap:97 FLAC/48000/2", 7680, flacFrame4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := trackFromMedia(t, tc.media)
			frames := 0
			c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) {
				frames++
				if f.MediaGap != 0 {
					t.Errorf("frame %d: MediaGap = %v, want 0", frames, f.MediaGap)
				}
			}}}
			for i := range uint32(200) {
				c.process(tr, rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 97, SequenceNumber: uint16(i), Timestamp: i * tc.step, SSRC: 1},
					Payload: tc.payload,
				}, time.Unix(1, 0))
			}
			if frames < 200 {
				t.Errorf("delivered %d frames, want at least 200", frames)
			}
		})
	}
}

// A FLAC frame rarely fits one packet. When the first fragment is lost, the rest of the
// frame is malformed, and the next frame reports the loss and the span of the whole frame.
func TestMediaGapFragmentedFLAC(t *testing.T) {
	t.Parallel()
	const frameTicks, fragments = 4096, 3
	const frameTime = 85333333 * time.Nanosecond // 4096 samples at 48 kHz
	tr := trackFromMedia(t, "a=rtpmap:97 FLAC/48000/2")
	var got []audiostream.Frame
	c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) { got = append(got, f) }}}
	send := func(i int, lost ...int) {
		got = got[:0]
		for f := range fragments {
			if slices.Contains(lost, f) {
				continue
			}
			payload := []byte{0, 1, 2, 3}
			if f == 0 {
				payload = flacFrame4096
			}
			c.process(tr, rtp.Packet{
				Header:  rtp.Header{Version: 2, Marker: f == fragments-1, PayloadType: 97, SequenceNumber: uint16(i*fragments + f), Timestamp: uint32(i) * frameTicks, SSRC: 1},
				Payload: payload,
			}, time.Unix(1, 0))
		}
	}
	frame := func(i, seqGap int) time.Duration {
		t.Helper()
		send(i)
		if len(got) != 1 {
			t.Fatalf("frame %d: delivered %d frames, want 1", i, len(got))
		}
		if got[0].SeqGap != seqGap {
			t.Errorf("frame %d: SeqGap = %d, want %d", i, got[0].SeqGap, seqGap)
		}
		return got[0].MediaGap
	}
	for i := range 20 {
		if gap := frame(i, 0); gap != 0 {
			t.Fatalf("frame %d: MediaGap = %v, want 0", i, gap)
		}
	}
	send(20, 0)
	if n := tr.malformed.Load(); len(got) != 0 || n != fragments-1 {
		t.Errorf("frame without its first fragment: delivered %d frames, malformed = %d, want 0 and %d", len(got), n, fragments-1)
	}
	if gap := frame(21, 1); gap != frameTime {
		t.Errorf("after that frame: MediaGap = %v, want %v", gap, frameTime)
	}
	// Frame 22 is lost whole.
	if gap := frame(23, fragments); gap != frameTime {
		t.Errorf("after a lost frame: MediaGap = %v, want %v", gap, frameTime)
	}
}

// When the sender's clock steps back for good, PTS goes on, no frame reports a gap
// at the step, and a real one is still measured after it.
func TestPTSAcrossClockStep(t *testing.T) {
	t.Parallel()
	const clock = 48000
	au := []byte{1, 2}
	for _, tc := range []struct {
		name     string
		media    string
		ticks    uint32 // length of one frame
		payload  []byte
		frames   int // per packet
		measured bool
	}{
		{"L16", "a=rtpmap:97 L16/48000", 960, make([]byte, 2*960), 1, true},
		{"AAC, three units a packet", aacMedia("48000/2", "1190"), 1024, buildAUHeaders(au, au, au), 3, true},
		{"unknown codec", "a=rtpmap:97 X-UNKNOWN/48000", 960, []byte{1}, 1, false},
	} {
		for _, step := range []struct {
			name    string
			back    uint32
			restart bool // the sequence numbers start over too
		}{
			{"to before the first stamp", 15 * clock, false},
			{"to after the first stamp", 5 * clock, false},
			{"with new sequence numbers", 15 * clock, true},
		} {
			t.Run(tc.name+", "+step.name, func(t *testing.T) {
				t.Parallel()
				tr := trackFromMedia(t, tc.media)
				var got []audiostream.Frame
				c := &Client{cfg: Config{OnFrame: func(f audiostream.Frame) { got = append(got, f) }}}

				packet := uint32(tc.frames) * tc.ticks
				seq, ts := uint16(20000), uint32(clock)
				var pos uint32 // where the packet belongs, from the first one
				next := func() { seq, ts, pos = seq+1, ts+packet, pos+packet }
				send := func(gap time.Duration) {
					t.Helper()
					got = got[:0]
					c.process(tr, rtp.Packet{
						Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 97, SequenceNumber: seq, Timestamp: ts, SSRC: 1},
						Payload: tc.payload,
					}, time.Unix(1, 0))
					if len(got) != tc.frames {
						t.Fatalf("delivered %d frames, want %d", len(got), tc.frames)
					}
					for i := range got {
						want := time.Duration(pos+uint32(i)*tc.ticks) * time.Second / clock
						if got[i].PTS != want || got[i].MediaGap != gap {
							t.Fatalf("frame %d at %v: PTS = %v, MediaGap = %v, want a gap of %v", i, want, got[i].PTS, got[i].MediaGap, gap)
						}
						gap = 0 // only the first frame of a packet carries it
					}
					next()
				}

				for range 10 * clock / packet {
					send(0)
				}
				ts -= step.back
				if step.restart {
					seq = 1
				}
				for range clock / packet {
					send(0)
				}
				if !tc.measured {
					return
				}
				next() // lost
				send(time.Duration(packet) * time.Second / clock)
			})
		}
	}
}
