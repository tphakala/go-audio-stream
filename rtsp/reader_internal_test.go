package rtsp

import (
	"strings"
	"testing"
	"time"

	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// The resync gate classifies an interleaved frame header by its channel byte:
// a channel the session bound re-locks the stream, an unbound one is garbage,
// and a header not yet fully read must be filled rather than discarded.
func TestGateResyncFrame(t *testing.T) {
	t.Parallel()
	bound := func() *Client {
		c := &Client{}
		c.channels.Store(newChannelTable(nil, &track{id: 0}, 0, 1))
		return c
	}

	cases := []struct {
		name string
		c    *Client
		buf  []byte
		want resyncVerdict
	}{
		{name: "bound rtp channel", c: bound(), buf: []byte{'$', 0x00, 0x00, 0x04}, want: resyncAccept},
		{name: "bound rtcp channel", c: bound(), buf: []byte{'$', 0x01, 0x00, 0x04}, want: resyncAccept},
		{name: "unbound channel", c: bound(), buf: []byte{'$', 0x07, 0x00, 0x04}, want: resyncDiscard},
		{name: "channel byte not read yet", c: bound(), buf: []byte{'$'}, want: resyncFill},
		// Before the first Setup the table is nil, so nothing is vouched for
		// and every frame-looking byte run stays garbage.
		{name: "no table yet", c: &Client{}, buf: []byte{'$', 0x00, 0x00, 0x04}, want: resyncDiscard},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.c.rbuf = tc.buf
			if got := tc.c.gateResyncFrame(); got != tc.want {
				t.Errorf("gateResyncFrame() = %d, want %d", got, tc.want)
			}
		})
	}
}

// The gate reads the channel byte at the parse offset, not at the head of the
// accumulation buffer, so a partially consumed buffer is classified correctly.
func TestGateResyncFrameHonoursParseOffset(t *testing.T) {
	t.Parallel()
	c := &Client{}
	c.channels.Store(newChannelTable(nil, &track{id: 0}, 4, 5))
	c.rbuf = []byte{0xff, 0xff, '$', 0x04, 0x00, 0x02}
	c.start = 2
	if got := c.gateResyncFrame(); got != resyncAccept {
		t.Errorf("gateResyncFrame() = %d, want resyncAccept at start=%d", got, c.start)
	}
}

// The discard path admits a frame as re-lock evidence only when it looks like a
// real RTP packet: at least a full header, and version 2. Both halves matter,
// because a run of >=12-byte non-RTP garbage on a discarded track's channel
// would otherwise clear the resync budget during a desync. This guards the
// version check directly, which the integration tests miss: one frames a
// sub-header payload that short-circuits before the version compare, the other
// asserts only allocation.
func TestDiscardTrackUsableVerdict(t *testing.T) {
	t.Parallel()
	c := &Client{}
	tr := &track{id: 0, discard: true}
	c.channels.Store(newChannelTable(nil, tr, 0, 1))

	header := func(b0 byte) InterleavedFrame {
		p := make([]byte, rtp.HeaderSize)
		p[0] = b0
		return InterleavedFrame{Channel: 0, Payload: p}
	}
	cases := []struct {
		name   string
		frame  InterleavedFrame
		usable bool
	}{
		{name: "valid version 2", frame: header(0x80), usable: true},
		{name: "wrong version", frame: header(0x00), usable: false},
		{name: "too short", frame: InterleavedFrame{Channel: 0, Payload: []byte{0x80, 0x00}}, usable: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.handleInterleaved(tc.frame); got != tc.usable {
				t.Errorf("handleInterleaved usable = %v, want %v", got, tc.usable)
			}
		})
	}
}

// A frame on a discard track's RTCP channel is not media: it is counted
// nowhere and never stamps the media clock, yet it still returns the same shape
// check the RTP branch does so it cannot clear the resync budget any more
// easily than real RTP. Before the isRTCP-before-discard restructure the
// discard branch swallowed these compounds and inflated Packets and the byte
// count, so this pins the fix at the routing level, where an integration test
// cannot see the exact zero.
func TestDiscardTrackRTCPChannelNotCounted(t *testing.T) {
	t.Parallel()
	// newChannelTable binds channel 0 as RTP and channel 1 as RTCP, both to tr.
	rtcpFrame := func(payload []byte) InterleavedFrame {
		return InterleavedFrame{Channel: 1, Payload: payload}
	}
	full := make([]byte, rtp.HeaderSize)
	full[0] = 0x80 // version 2, so the shape check passes
	cases := []struct {
		name   string
		frame  InterleavedFrame
		usable bool
	}{
		{name: "version 2 compound", frame: rtcpFrame(full), usable: true},
		{name: "short compound", frame: rtcpFrame([]byte{0x80, 0xC9}), usable: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{}
			tr := &track{id: 0, discard: true}
			c.channels.Store(newChannelTable(nil, tr, 0, 1))
			if got := c.handleInterleaved(tc.frame); got != tc.usable {
				t.Errorf("handleInterleaved usable = %v, want %v (verdict expression must be unchanged)", got, tc.usable)
			}
			if got := tr.packets.Load(); got != 0 {
				t.Errorf("packets = %d, want 0 (an RTCP compound must not count as a media packet)", got)
			}
			if got := tr.wireBytes.Load(); got != 0 {
				t.Errorf("wireBytes = %d, want 0 (RTCP is excluded from the RTP-channel wire count)", got)
			}
			if got := tr.payloadBytes.Load(); got != 0 {
				t.Errorf("payloadBytes = %d, want 0", got)
			}
			if got := tr.lastFrameUnixNano.Load(); got != 0 {
				t.Errorf("lastFrameUnixNano = %d, want 0 (RTCP is not a media-liveness stamp)", got)
			}
		})
	}
}

// A frame on an ACTIVE track's RTCP channel is routed to handleRTCP, which
// touches none of the RTP-channel media counters. Sentinels are preloaded so
// the assertion proves the RTCP path leaves them alone rather than merely never
// having set them.
func TestActiveTrackRTCPDoesNotStampMediaCounters(t *testing.T) {
	t.Parallel()
	c := &Client{}
	tr := &track{id: 0} // active: discard is false
	c.channels.Store(newChannelTable(nil, tr, 0, 1))

	tr.lastFrameUnixNano.Store(12345)
	tr.wireBytes.Store(999)
	tr.packets.Store(7)
	tr.payloadBytes.Store(42)

	// An 8-byte Receiver Report on the RTCP channel: a well-formed compound that
	// carries no Sender Report.
	rtcp := InterleavedFrame{Channel: 1, Payload: []byte{0x80, 0xC9, 0x00, 0x01, 0xCA, 0xFE, 0xBA, 0xBE}}
	c.handleInterleaved(rtcp)

	if got := tr.lastFrameUnixNano.Load(); got != 12345 {
		t.Errorf("lastFrameUnixNano = %d, want 12345 (RTCP must not stamp the media clock)", got)
	}
	if got := tr.wireBytes.Load(); got != 999 {
		t.Errorf("wireBytes = %d, want 999 (RTCP is excluded from the RTP-channel wire count)", got)
	}
	if got := tr.packets.Load(); got != 7 {
		t.Errorf("packets = %d, want 7 (RTCP is not a media packet)", got)
	}
	if got := tr.payloadBytes.Load(); got != 42 {
		t.Errorf("payloadBytes = %d, want 42", got)
	}
}

// A shape-invalid frame on a discard track's RTP channel is wire traffic and
// liveness evidence but not an accepted packet: WireBytes and LastFrameAt
// advance while Packets does not, so a peer cannot inflate the packet count
// with garbage on a discarded channel. This pins the shape-gated increment.
func TestDiscardTrackShapeInvalidNotCountedAsPacket(t *testing.T) {
	t.Parallel()
	// newChannelTable binds channel 0 as the RTP channel and channel 1 as RTCP.
	rtpFrame := func(payload []byte) InterleavedFrame {
		return InterleavedFrame{Channel: 0, Payload: payload}
	}
	valid := make([]byte, rtp.HeaderSize)
	valid[0] = 0x80 // version 2, a full header: shape-valid
	wrongVersion := make([]byte, rtp.HeaderSize)
	wrongVersion[0] = 0x00 // full length but version 0
	cases := []struct {
		name       string
		frame      InterleavedFrame
		wantPacket uint64
	}{
		{name: "shape valid counts", frame: rtpFrame(valid), wantPacket: 1},
		{name: "too short", frame: rtpFrame([]byte{0x80, 0x00}), wantPacket: 0},
		{name: "wrong version", frame: rtpFrame(wrongVersion), wantPacket: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{}
			tr := &track{id: 0, discard: true}
			c.channels.Store(newChannelTable(nil, tr, 0, 1))
			c.handleInterleaved(tc.frame)
			if got := tr.packets.Load(); got != tc.wantPacket {
				t.Errorf("packets = %d, want %d (only a shape-valid frame is an accepted packet)", got, tc.wantPacket)
			}
			// Every RTP-channel frame counts as wire traffic and stamps the media
			// clock, shape-valid or not.
			wantWire := interleavedHeaderLen + uint64(len(tc.frame.Payload))
			if got := tr.wireBytes.Load(); got != wantWire {
				t.Errorf("wireBytes = %d, want %d (every RTP-channel frame is wire traffic)", got, wantWire)
			}
			if tr.lastFrameUnixNano.Load() == 0 {
				t.Error("lastFrameUnixNano is 0, want the frame's arrival stamp")
			}
			if got := tr.payloadBytes.Load(); got != 0 {
				t.Errorf("payloadBytes = %d, want 0 (a discard track is never parsed)", got)
			}
		})
	}
}

// A shape-valid RTP packet whose payload type is foreign to the track is
// dropped before Observe and is NOT usable re-lock evidence: handleInterleaved
// returns false, so a burst of such frames cannot clear the resync budget. The
// matching-payload-type control returns true, proving the false verdict is the
// payload-type decision and not a blanket rejection. This pins the usable
// verdict process returns to the reader, the exact corner that regressed when
// process briefly returned nothing and handleInterleaved always reported true.
func TestActiveTrackForeignPayloadTypeNotUsable(t *testing.T) {
	t.Parallel()

	// Foreign payload type 97 against a track whose SDP declared 96.
	foreign := &track{id: 0, sdpPayloadType: 96}
	cf := &Client{}
	cf.channels.Store(newChannelTable(nil, foreign, 0, 1))
	foreignFrame := InterleavedFrame{Channel: 0, Payload: buildTestRTP(97, 1, 0, 0x0A0B0C0D, []byte{0xff})}
	if usable := cf.handleInterleaved(foreignFrame); usable {
		t.Error("handleInterleaved usable = true for a foreign payload type, want false (must not clear the resync budget)")
	}
	if got := foreign.malformed.Load(); got != 1 {
		t.Errorf("malformed = %d, want 1 (a foreign payload type is counted as malformed)", got)
	}
	if got := foreign.packets.Load(); got != 0 {
		t.Errorf("packets = %d, want 0 (a foreign payload type is dropped before delivery)", got)
	}

	// The declared payload type on the same shape is usable, so the false above
	// is the payload-type verdict, not a rejection of every packet.
	match := &track{id: 0, sdpPayloadType: 96}
	cm := &Client{}
	cm.channels.Store(newChannelTable(nil, match, 0, 1))
	matchFrame := InterleavedFrame{Channel: 0, Payload: buildTestRTP(96, 1, 0, 0x0A0B0C0D, []byte{0xff})}
	if usable := cm.handleInterleaved(matchFrame); !usable {
		t.Error("handleInterleaved usable = false for the declared payload type, want true")
	}
	if got := match.packets.Load(); got != 1 {
		t.Errorf("packets = %d, want 1 (the declared payload type is delivered)", got)
	}
}

// The watchdog's deadline must carry a monotonic reading. Without one the
// runtime compares it with the wall clock, and a clock step (NTP setting the time
// of a board without an RTC) ends a live session or hides a dead one.
func TestReadDeadlineIsMonotonic(t *testing.T) {
	conn := newScriptedConn(nil)
	c := newClient(&Config{ReadIdle: time.Second}, conn, &target{})
	c.playing.Store(true)
	c.armReadDeadline()
	// time.Time exposes its monotonic reading only through String.
	if got := conn.readDeadline.String(); !strings.Contains(got, " m=") {
		t.Errorf("read deadline %q has no monotonic reading", got)
	}
}
