package udpsource

import (
	"slices"
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// flacFrame4096 is the start of a FLAC frame: 4096 samples at 48 kHz.
var flacFrame4096 = []byte{0xff, 0xf8, 0xca, 0x88, 0x00, 0x9e}

// Every codec goes through the same script, from the Config to the delivered
// frame: a codec wired with the wrong frame length or unit reports a gap on a
// contiguous stream, or a wrong length for a real one.
func TestMediaGap(t *testing.T) {
	t.Parallel()
	aacUnits := buildAACHBR([][]byte{aacAUHeader16(2, 0), aacAUHeader16(2, 0)}, [][]byte{{1, 2}, {3, 4}})
	opus20ms := []byte{0x78, 1, 2, 3}
	streamInfo := make([]byte, 34)
	copy(streamInfo[10:], []byte{0x0b, 0xb8, 0x02}) // 48 kHz

	for _, tc := range []struct {
		name     string
		codec    audiostream.Codec
		clock    int
		channels int
		ticks    uint32 // length of one packet
		payload  []byte
		rejected []byte // a payload the codec rejects, nil when it rejects none
		measured bool
		checked  bool // measured only after a second of matching timestamps
	}{
		{"L16 stereo", audiostream.CodecL16{ClockRate: 48000, Channels: 2}, 48000, 2, 480, make([]byte, 4*480), make([]byte, 2), true, false},
		{"G.711 mono", audiostream.CodecG711{Law: audiostream.ALaw}, 8000, 1, 160, make([]byte, 160), nil, true, false},
		{"G.711 stereo", audiostream.CodecG711{Law: audiostream.MuLaw}, 8000, 2, 160, make([]byte, 2*160), nil, true, false},
		{"G.726", audiostream.CodecG726{BitRate: audiostream.G726Rate32}, 8000, 1, 160, make([]byte, 80), nil, true, false},
		{"Opus", audiostream.CodecOpus{}, 48000, 0, 960, opus20ms, []byte{}, true, false},
		{"AAC, 960 samples", audiostream.CodecAAC{AudioSpecificConfig: []byte{0x13, 0x14}}, 90000, 0, 2 * 3600, aacUnits, []byte{0}, true, true},
		{"AAC without a config", audiostream.CodecAAC{}, 24000, 0, 2 * 1024, aacUnits, []byte{0}, false, true},
		{"FLAC", audiostream.CodecFLAC{}, 48000, 0, 4096, flacFrame4096, []byte{}, true, true},
		{"FLAC, rate in STREAMINFO", audiostream.CodecFLAC{StreamInfo: streamInfo}, 48000, 0, 4096,
			[]byte{0xff, 0xf8, 0xc0, 0x88, 0x00, 0x19}, []byte{}, true, true},
		{"unknown codec", audiostream.CodecUnknown{}, 8000, 0, 160, make([]byte, 160), nil, false, false},
		{"Opus on a 90 kHz clock", audiostream.CodecOpus{}, 90000, 0, 1800, opus20ms, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []audiostream.Frame
			c := &Client{cfg: Config{
				Mode: ModeRTP, PayloadType: 97, Codec: tc.codec, ClockRate: tc.clock, Channels: tc.channels,
				AAC:     AACParams{SizeLength: 13, IndexLength: 3, IndexDeltaLength: 3},
				OnFrame: func(f audiostream.Frame) { got = append(got, f) },
			}}
			if err := c.resolveFormat(); err != nil {
				t.Fatalf("resolveFormat: %v", err)
			}

			process := func(seq uint16, ts, ssrc uint32, payload []byte) {
				got = got[:0]
				c.processRTP(rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: true, PayloadType: 97, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc},
					Payload: payload,
				}, time.Unix(1, 0))
			}
			send := func(step string, seq uint16, ts, ssrc uint32, want time.Duration, wantSeqGap int) {
				t.Helper()
				process(seq, ts, ssrc, tc.payload)
				frames := 1
				if _, ok := tc.codec.(audiostream.CodecAAC); ok {
					frames = 2
				}
				if len(got) != frames {
					t.Fatalf("%s: delivered %d frames, want %d", step, len(got), frames)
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
				lead = uint32(tc.clock)/tc.ticks + 2
			}

			ts := -tc.ticks // the second packet starts on the 32-bit wrap
			for i := lead; i > 0; i-- {
				send("leading up to the first", uint16(1-i), ts-i*tc.ticks, 1, 0, 0)
			}
			send("first", 1, ts, 1, 0, 0)
			ts += tc.ticks
			send("contiguous across the wrap", 2, ts, 1, 0, 0)
			ts += tc.ticks + uint32(tc.clock)/2
			send("500 ms dropped by the sender", 3, ts, 1, 500*time.Millisecond, 0)

			packet := time.Duration(tc.ticks) * time.Second / time.Duration(tc.clock)
			// The span of a packet that delivered nothing is missing, whether its
			// payload was rejected or the sender never sent it.
			ts += tc.ticks
			seq := uint16(4)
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

			ts += 3 * uint32(tc.clock)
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
				ts += tc.ticks + uint32(tc.clock)/2
				send("500 ms dropped within a second of the new SSRC", seq, ts, 2, 0, 0)
				contiguous(lead)
			}
			// Only a hole tells whether measuring moved on to the new source: against
			// the old position its frames just look early.
			ts += tc.ticks + uint32(tc.clock)/2
			send("500 ms dropped after the new SSRC", seq+1, ts, 2, 500*time.Millisecond, 0)
		})
	}
}

// A FLAC frame rarely fits one packet. When the first fragment is lost, the rest of the
// frame is malformed, and the next frame reports the loss and the span of the whole frame.
func TestMediaGapFragmentedFLAC(t *testing.T) {
	t.Parallel()
	const frameTicks, fragments = 4096, 3
	const frameTime = 85333333 * time.Nanosecond // 4096 samples at 48 kHz
	var got []audiostream.Frame
	c := &Client{cfg: Config{
		Mode: ModeRTP, PayloadType: 97, Codec: audiostream.CodecFLAC{}, ClockRate: 48000,
		OnFrame: func(f audiostream.Frame) { got = append(got, f) },
	}}
	if err := c.resolveFormat(); err != nil {
		t.Fatalf("resolveFormat: %v", err)
	}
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
			c.processRTP(rtp.Packet{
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
	if n := c.malformed.Load(); len(got) != 0 || n != fragments-1 {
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
