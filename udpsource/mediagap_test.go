package udpsource

import (
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// Every codec goes through the same script, from the Config to the delivered
// frame: a codec wired with the wrong frame length or unit reports a gap on a
// contiguous stream, or a wrong length for a real one.
func TestMediaGap(t *testing.T) {
	t.Parallel()
	opus20ms := []byte{0x78, 1, 2, 3}

	for _, tc := range []struct {
		name     string
		codec    audiostream.Codec
		clock    int
		channels int
		ticks    uint32 // length of one packet
		payload  []byte
		rejected []byte // a payload the codec rejects, nil when it rejects none
		measured bool
	}{
		{"L16 stereo", audiostream.CodecL16{ClockRate: 48000, Channels: 2}, 48000, 2, 480, make([]byte, 4*480), make([]byte, 2), true},
		{"G.711 mono", audiostream.CodecG711{Law: audiostream.ALaw}, 8000, 1, 160, make([]byte, 160), nil, true},
		{"G.711 stereo", audiostream.CodecG711{Law: audiostream.MuLaw}, 8000, 2, 160, make([]byte, 2*160), nil, true},
		{"G.726", audiostream.CodecG726{BitRate: audiostream.G726Rate32}, 8000, 1, 160, make([]byte, 80), nil, true},
		{"Opus", audiostream.CodecOpus{}, 48000, 0, 960, opus20ms, []byte{}, true},
		{"unknown codec", audiostream.CodecUnknown{}, 8000, 0, 160, make([]byte, 160), nil, false},
		{"Opus on a 90 kHz clock", audiostream.CodecOpus{}, 90000, 0, 1800, opus20ms, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []audiostream.Frame
			c := &Client{cfg: Config{
				Mode: ModeRTP, PayloadType: 97, Codec: tc.codec, ClockRate: tc.clock, Channels: tc.channels,
				OnFrame: func(f audiostream.Frame) { got = append(got, f) },
			}}
			if err := c.resolveFormat(); err != nil {
				t.Fatalf("resolveFormat: %v", err)
			}

			process := func(seq uint16, ts, ssrc uint32, payload []byte) {
				got = got[:0]
				c.processRTP(rtp.Packet{
					Header:  rtp.Header{Version: 2, PayloadType: 97, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc},
					Payload: payload,
				}, time.Unix(1, 0))
			}
			send := func(step string, seq uint16, ts, ssrc uint32, want time.Duration, wantSeqGap int) {
				t.Helper()
				process(seq, ts, ssrc, tc.payload)
				if len(got) != 1 {
					t.Fatalf("%s: delivered %d frames, want 1", step, len(got))
				}
				if !tc.measured {
					want = 0
				}
				if got[0].MediaGap != want || got[0].SeqGap != wantSeqGap {
					t.Errorf("%s: MediaGap = %v, SeqGap = %d, want %v and %d", step, got[0].MediaGap, got[0].SeqGap, want, wantSeqGap)
				}
			}

			ts := -tc.ticks // the second packet starts on the 32-bit wrap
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
			send("new SSRC", 100, ts, 2, 0, 0)
			// Only a hole tells whether measuring moved on to the new source: against
			// the old position its frames just look early.
			ts += tc.ticks + uint32(tc.clock)/2
			send("500 ms dropped after the new SSRC", 101, ts, 2, 500*time.Millisecond, 0)
		})
	}
}
