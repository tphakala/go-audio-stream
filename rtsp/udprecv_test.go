package rtsp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// buildTestRTP marshals a minimal RTP packet: version 2, no padding, extension
// or CSRC, the given payload type, sequence, timestamp and SSRC, and payload.
// It is the wire-format counterpart the UDP receive path parses.
func buildTestRTP(pt uint8, seq uint16, ts, ssrc uint32, payload []byte) []byte {
	buf := make([]byte, rtp.HeaderSize+len(payload))
	buf[0] = 0x80 // version 2
	buf[1] = pt & 0x7f
	binary.BigEndian.PutUint16(buf[2:4], seq)
	binary.BigEndian.PutUint32(buf[4:8], ts)
	binary.BigEndian.PutUint32(buf[8:12], ssrc)
	copy(buf[rtp.HeaderSize:], payload)
	return buf
}

// recvHarness drives runRTPReceiver over a real loopback UDP socket without a
// full RTSP handshake: it feeds datagrams from a local sender and captures the
// delivered frames.
type recvHarness struct {
	t        *testing.T
	c        *Client
	tr       *track
	m        *mediaSockets
	send     *net.UDPConn
	rtcpSend *net.UDPConn
	rtcpAddr *net.UDPAddr
	remote   net.Conn
	frames   chan audiostream.Frame
	baseline int
}

type harnessOpts struct {
	readIdle time.Duration
	playing  bool
	// peerIP overrides the negotiated media peer IP the receiver filters on.
	// The zero value (nil) uses the loopback sender's IP, so datagrams are
	// accepted; a mismatching IP makes the loopback sender foreign, so its
	// datagrams are dropped by the source-address filter.
	peerIP net.IP
}

// loopbackUDP binds a UDP socket to an explicit 127.0.0.1 address, so the source
// IP of datagrams a loopback sender delivers is deterministically 127.0.0.1 (the
// wildcard bind openMediaSockets uses would leave the family ambiguous).
func loopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	return conn
}

// newRecvHarness builds a raw-delivery track wired to a real loopback UDP socket
// pair, with a sender dialing the RTP socket. The track adopts the first payload
// type it sees (sdpPayloadType unknown), so every test packet is accepted. The
// media peers are set to opts.peerIP (default 127.0.0.1, matching the sender) so
// the source-address filter admits the sender unless a test overrides it.
func newRecvHarness(t *testing.T, opts harnessOpts) *recvHarness {
	t.Helper()
	peerIP := opts.peerIP
	if peerIP == nil {
		peerIP = net.IPv4(127, 0, 0, 1)
	}
	rtpConn := loopbackUDP(t)
	rtcpConn := loopbackUDP(t)
	rtpAddr, ok := rtpConn.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("rtpConn LocalAddr is %T, want *net.UDPAddr", rtpConn.LocalAddr())
	}
	rtcpAddr, ok := rtcpConn.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("rtcpConn LocalAddr is %T, want *net.UDPAddr", rtcpConn.LocalAddr())
	}
	m := &mediaSockets{
		rtpConn:  rtpConn,
		rtcpConn: rtcpConn,
		rtpPeer:  &net.UDPAddr{IP: peerIP, Port: rtpAddr.Port},
		rtcpPeer: &net.UDPAddr{IP: peerIP, Port: rtcpAddr.Port},
	}
	local, remote := net.Pipe()
	frames := make(chan audiostream.Frame, 256)
	tr := &track{id: 0, kind: deliverRaw, clockRate: 8000, sdpPayloadType: payloadTypeUnknown}
	c := &Client{
		conn:    local,
		closing: make(chan struct{}),
		media:   map[int]*mediaSockets{tr.id: m},
		tracks:  []*track{tr},
	}
	c.cfg.ReadIdle = opts.readIdle
	c.cfg.OnFrame = func(f audiostream.Frame) {
		cp := f
		cp.Data = bytes.Clone(f.Data)
		select {
		case frames <- cp:
		default:
		}
	}
	if opts.playing {
		c.playing.Store(true)
	}
	send, err := net.DialUDP("udp", nil, rtpAddr)
	if err != nil {
		_ = m.Close()
		t.Fatalf("dial sender: %v", err)
	}
	return &recvHarness{t: t, c: c, tr: tr, m: m, send: send, rtcpAddr: rtcpAddr, remote: remote, frames: frames}
}

// start records the goroutine baseline and launches the RTP receiver under the
// same udpWG discipline Play uses.
func (h *recvHarness) start() {
	h.baseline = runtime.NumGoroutine()
	h.c.udpWG.Add(1)
	go h.c.runRTPReceiver(h.tr, h.m)
}

// startTracks launches the receivers of every track, the way Play does.
func (h *recvHarness) startTracks() {
	h.baseline = runtime.NumGoroutine()
	h.c.udpWG.Add(2 * len(h.c.tracks))
	h.c.startUDPReceivers(h.c.tracks)
}

// startRTCP records the goroutine baseline and launches the RTCP receiver, the
// way Play does for a track's RTCP socket.
func (h *recvHarness) startRTCP() {
	h.baseline = runtime.NumGoroutine()
	h.c.udpWG.Add(1)
	go h.c.runRTCPReceiver(h.tr, h.m)
}

// sendRTCP writes one datagram to the receiver's RTCP socket, dialing a sender
// on first use. The sender binds an ephemeral loopback port, so its source IP is
// 127.0.0.1, matching the RTP sender.
func (h *recvHarness) sendRTCP(pkt []byte) {
	h.t.Helper()
	if h.rtcpSend == nil {
		s, err := net.DialUDP("udp", nil, h.rtcpAddr)
		if err != nil {
			h.t.Fatalf("dial rtcp sender: %v", err)
		}
		h.rtcpSend = s
	}
	if _, err := h.rtcpSend.Write(pkt); err != nil {
		h.t.Fatalf("send rtcp: %v", err)
	}
}

// waitCounter polls an atomic counter until it reaches want or the deadline
// passes, so a test can synchronize on the discard receiver having processed a
// datagram without a frame-delivery channel to wait on.
func waitCounter(t *testing.T, get func() uint64, want uint64, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := get(); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %d, want %d (timed out)", name, get(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// sendRTP writes one RTP datagram to the receiver's RTP socket.
func (h *recvHarness) sendRTP(pkt []byte) {
	h.t.Helper()
	if _, err := h.send.Write(pkt); err != nil {
		h.t.Fatalf("send: %v", err)
	}
}

// waitFrame returns the next delivered frame or fails on timeout.
func (h *recvHarness) waitFrame() audiostream.Frame {
	h.t.Helper()
	select {
	case f := <-h.frames:
		return f
	case <-time.After(2 * time.Second):
		h.t.Fatal("timed out waiting for a delivered frame")
		return audiostream.Frame{}
	}
}

// cleanup closes the media sockets, joins the receiver, asserts no goroutine
// outlived it, and drops the sender/pipe.
func (h *recvHarness) cleanup() {
	h.t.Helper()
	h.c.closeMediaSockets()
	h.c.udpWG.Wait()
	assertGoroutinesSettled(h.t, h.baseline)
	_ = h.send.Close()
	if h.rtcpSend != nil {
		_ = h.rtcpSend.Close()
	}
	_ = h.remote.Close()
}

// stop funnels a normal Close and then cleans up.
func (h *recvHarness) stop() {
	h.t.Helper()
	h.c.initiateShutdown(audiostream.ErrClosed)
	h.cleanup()
}

// assertGoroutinesSettled polls until the live goroutine count returns to
// baseline, dumping stacks on failure. It is the internal-package counterpart
// of assertNoGoroutineLeak, so callers must not be parallel.
func assertGoroutinesSettled(t *testing.T, baseline int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= baseline {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("goroutine leak: have %d, baseline %d\n%s", n, baseline, buf)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// In-order datagrams deliver in order with no reported gap.
func TestUDPRecvInOrder(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.start()

	const ssrc = 0x11111111
	for i := range uint16(3) {
		h.sendRTP(buildTestRTP(96, 100+i, uint32(100+i), ssrc, []byte{byte(i)}))
	}
	for i := range 3 {
		f := h.waitFrame()
		if f.RTPTime != uint32(100+i) {
			t.Errorf("frame %d RTPTime = %d, want %d", i, f.RTPTime, 100+i)
		}
		if f.SeqGap != 0 {
			t.Errorf("frame %d SeqGap = %d, want 0", i, f.SeqGap)
		}
	}
	h.stop()
}

// Datagrams arriving out of order are resequenced before delivery, with no gap.
func TestUDPRecvReordered(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.start()

	const ssrc = 0x22222222
	// N is delivered first, then N+2 arrives before N+1: the Reorderer holds
	// N+2 until N+1 completes the run, then releases N+1, N+2 in order.
	h.sendRTP(buildTestRTP(96, 200, 200, ssrc, []byte{0}))
	if f := h.waitFrame(); f.RTPTime != 200 {
		t.Fatalf("first frame RTPTime = %d, want 200", f.RTPTime)
	}
	h.sendRTP(buildTestRTP(96, 202, 202, ssrc, []byte{2}))
	h.sendRTP(buildTestRTP(96, 201, 201, ssrc, []byte{1}))

	for _, want := range []uint32{201, 202} {
		f := h.waitFrame()
		if f.RTPTime != want {
			t.Errorf("resequenced frame RTPTime = %d, want %d", f.RTPTime, want)
		}
		if f.SeqGap != 0 {
			t.Errorf("resequenced frame RTPTime %d SeqGap = %d, want 0", f.RTPTime, f.SeqGap)
		}
	}
	h.stop()
}

func TestUDPRecvSequenceRestart(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.start()
	for i, seq := range []uint16{20000, 0, 1, 2} {
		h.sendRTP(buildTestRTP(96, seq, uint32(i), 7, []byte{1}))
	}
	for i := range uint32(4) {
		if f := h.waitFrame(); f.RTPTime != i || f.SeqGap != 0 {
			t.Errorf("frame %d: RTPTime = %d, SeqGap = %d, want %d and 0", i, f.RTPTime, f.SeqGap, i)
		}
	}
	h.stop()
	if d := h.tr.duplicates.Load() + h.tr.reorderDrops.Load(); d != 1 {
		t.Errorf("Duplicates = %d, want 1", d)
	}
}

// A packet more than the reorder window ahead force-releases the gap, and the
// buffered packets past the hole surface the real loss as SeqGap == 1 on the
// first of them. It also proves the HOLD: the buffered run is NOT delivered
// until the force-triggering packet arrives. A Reorderer bypass would deliver
// each packet the instant it was pushed and trip the mid-run empty assertion.
func TestUDPRecvLoss(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.start()

	const ssrc = 0x33333333
	// Establish the release point at 300 and drain its frame, so the receiver
	// has provably processed it before the gap is opened.
	h.sendRTP(buildTestRTP(96, 300, 300, ssrc, []byte{0}))
	if f := h.waitFrame(); f.RTPTime != 300 {
		t.Fatalf("first frame RTPTime = %d, want 300", f.RTPTime)
	}

	// 301 is the lost packet and never arrives. Buffer 302 and 303 behind the
	// gap, then a sentinel 304, all within the reorder window so none forces a
	// release on its own. wireBytes is stamped before the Reorderer and the
	// receive goroutine processes datagrams strictly in order, so once wireBytes
	// counts all four datagrams the iterations for 302 and 303 are fully done:
	// under a passthrough (Reorderer bypassed) their frames would already have
	// been delivered by this point.
	h.sendRTP(buildTestRTP(96, 302, 302, ssrc, []byte{2}))
	h.sendRTP(buildTestRTP(96, 303, 303, ssrc, []byte{3}))
	h.sendRTP(buildTestRTP(96, 304, 304, ssrc, []byte{4}))
	// Four datagrams of rtp.HeaderSize+1 bytes each (300, 302, 303, 304).
	waitCounter(t, h.tr.wireBytes.Load, 4*(rtp.HeaderSize+1), "wireBytes")

	// The HOLD assertion: nothing past the gap has been delivered yet, because
	// the force-triggering packet has not arrived. A Reorderer bypass fails here.
	select {
	case f := <-h.frames:
		t.Fatalf("frame RTPTime %d delivered before the window was forced; packets past a gap must be HELD", f.RTPTime)
	default:
	}

	// A packet a full window ahead of the missing 301 forces the release point
	// past the hole, releasing the entire buffered run 302,303,304 in one burst.
	h.sendRTP(buildTestRTP(96, 301+rtp.MaxReorderWindow, 999, ssrc, []byte{9}))

	for idx, wantTS := range []uint32{302, 303, 304} {
		f := h.waitFrame()
		if f.RTPTime != wantTS {
			t.Fatalf("post-loss frame %d RTPTime = %d, want %d", idx, f.RTPTime, wantTS)
		}
		wantGap := 0
		if idx == 0 {
			wantGap = 1 // 301 lost, surfaced on the first frame released past the gap.
		}
		if f.SeqGap != wantGap {
			t.Errorf("post-loss frame %d (RTPTime %d) SeqGap = %d, want %d", idx, f.RTPTime, f.SeqGap, wantGap)
		}
	}
	h.stop()
}

// An SSRC change flushes and resets the Reorderer and re-baselines cleanly, and
// the change is counted exactly once.
func TestUDPRecvSSRCChange(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.start()

	const ssrcA = 0x44444444
	const ssrcB = 0x55555555
	h.sendRTP(buildTestRTP(96, 400, 400, ssrcA, []byte{0}))
	if f := h.waitFrame(); f.RTPTime != 400 {
		t.Fatalf("first frame RTPTime = %d, want 400", f.RTPTime)
	}
	h.sendRTP(buildTestRTP(96, 401, 401, ssrcA, []byte{1}))
	if f := h.waitFrame(); f.RTPTime != 401 {
		t.Fatalf("second frame RTPTime = %d, want 401", f.RTPTime)
	}
	// A new source with a fresh sequence space. The receiver must flush and
	// reset the Reorderer, and the new baseline delivers cleanly.
	h.sendRTP(buildTestRTP(96, 9000, 9000, ssrcB, []byte{7}))
	f := h.waitFrame()
	if f.RTPTime != 9000 {
		t.Errorf("post-SSRC frame RTPTime = %d, want 9000", f.RTPTime)
	}
	if f.SeqGap != 0 {
		t.Errorf("post-SSRC frame SeqGap = %d, want 0 (new baseline)", f.SeqGap)
	}
	if got := h.tr.ssrcResets.Load(); got != 1 {
		t.Errorf("ssrcResets = %d, want 1", got)
	}
	h.stop()
}

// With the watchdog armed and no datagrams arriving, the receiver funnels
// ErrReadTimeout and exits without leaking.
func TestUDPRecvWatchdogTimeout(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{readIdle: 60 * time.Millisecond, playing: true})
	h.start()

	// No datagrams: the read-idle deadline must fire and funnel a timeout.
	h.c.udpWG.Wait()
	if err := h.c.termError(); !errors.Is(err, audiostream.ErrReadTimeout) {
		t.Errorf("termErr = %v, want ErrReadTimeout", err)
	}
	h.cleanup()
}

// Time spent inside OnFrame is not silence from the peer: a callback longer than
// ReadIdle must not end a session whose next datagram is already in the socket.
func TestUDPSlowCallback(t *testing.T) {
	const readIdle = 300 * time.Millisecond
	h := newRecvHarness(t, harnessOpts{readIdle: readIdle, playing: true})
	deliver := h.c.cfg.OnFrame
	h.c.cfg.OnFrame = func(f audiostream.Frame) {
		if f.RTPTime == 1 {
			time.Sleep(readIdle + 100*time.Millisecond)
		}
		deliver(f)
	}
	h.sendRTP(buildTestRTP(96, 1, 1, 0xABCD, []byte{1}))
	h.sendRTP(buildTestRTP(96, 2, 2, 0xABCD, []byte{2}))
	h.start()
	for want := uint32(1); want <= 2; want++ {
		if f := h.waitFrame(); f.RTPTime != want {
			t.Errorf("frame RTPTime = %d, want %d", f.RTPTime, want)
		}
	}
	h.stop()
}

// A callback that ends the receive goroutine, as t.FailNow in a consumer's test
// does, ends the session and does not just silence the track.
func TestUDPGoexitInCallbackEndsSession(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.c.cfg.OnFrame = func(audiostream.Frame) { runtime.Goexit() }
	h.start()
	h.sendRTP(buildTestRTP(96, 1, 1, 0xABCD, []byte{1}))
	h.c.udpWG.Wait()
	if err := h.c.termError(); !errors.Is(err, audiostream.ErrCallbackExit) {
		t.Errorf("termErr = %v, want ErrCallbackExit", err)
	}
	h.cleanup()
}

// The RTCP receiver runs no callback and its end is not the session's: a failed
// read there must not be taken for a callback that ended its goroutine.
func TestUDPRTCPReadErrorKeepsSession(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.startRTCP()
	_ = h.m.rtcpConn.Close()
	h.c.udpWG.Wait()
	if err := h.c.termError(); err != nil {
		t.Errorf("termErr = %v, want none", err)
	}
	h.stop()
}

// The media watchdog anchors to the last accepted-from-peer datagram, not to
// wall clock at each read, so foreign-source traffic cannot hold a dead session
// open while accepted traffic keeps it alive.
func TestUDPRecvWatchdogAnchorsToAcceptedTraffic(t *testing.T) {
	t.Run("foreign traffic does not hold the session open", func(t *testing.T) {
		h := newRecvHarness(t, harnessOpts{
			readIdle: 80 * time.Millisecond,
			playing:  true,
			peerIP:   net.IPv4(192, 0, 2, 1), // the loopback sender (127.0.0.1) is foreign to this peer.
		})
		h.start()

		// Flood foreign-source datagrams faster than ReadIdle. fromPeer drops
		// them, so they must NOT advance the anchor; the session must still time
		// out ReadIdle after the start despite the steady inbound traffic.
		stop := make(chan struct{})
		senderDone := make(chan struct{})
		go func() {
			defer close(senderDone)
			pkt := buildTestRTP(96, 1, 1, 0xDEADBEEF, []byte{0})
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					_, _ = h.send.Write(pkt) // ignore errors: the socket closes at teardown.
				}
			}
		}()

		done := make(chan struct{})
		go func() { h.c.udpWG.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			close(stop)
			<-senderDone
			t.Fatal("receiver did not time out under a foreign-source flood within 2s")
		}
		close(stop)
		<-senderDone

		if err := h.c.termError(); !errors.Is(err, audiostream.ErrReadTimeout) {
			t.Errorf("termErr = %v, want ErrReadTimeout (foreign traffic must not reset the watchdog)", err)
		}
		h.cleanup()
	})

	// Everything the peer sends counts, whether or not it is usable audio. The session is
	// left to end, and it must not do so sooner than ReadIdle after the last datagram. A
	// machine that stalls can only make that later, or have a datagram read too late or not
	// at all. Such a session shows nothing, and another one has to.
	for _, tc := range []struct {
		name     string
		datagram []byte
		discard  bool
	}{
		{name: "valid RTP", datagram: buildTestRTP(96, 1, 1, 0x0BADC0DE, []byte{1})},
		{name: "malformed", datagram: []byte{0x80, 96, 0}},
		{name: "discarded track", datagram: buildTestRTP(96, 1, 1, 0x0BADC0DE, []byte{1}), discard: true},
	} {
		t.Run("peer traffic keeps the session alive: "+tc.name, func(t *testing.T) {
			const readIdle = 400 * time.Millisecond
			var h *recvHarness
			var lasted time.Duration
			var firstAt int64 // LastFrameAt well ahead of the second datagram
			for attempt := 1; ; attempt++ {
				h = newRecvHarness(t, harnessOpts{readIdle: readIdle, playing: true})
				h.tr.discard = tc.discard
				h.startTracks()
				_, _ = h.send.Write(tc.datagram) // fails once the session has ended
				time.Sleep(readIdle / 4)
				firstAt = h.tr.lastFrameUnixNano.Load()
				time.Sleep(readIdle / 4)
				sent := time.Now()
				_, _ = h.send.Write(tc.datagram) // late for the Reorderer, if it gets there
				h.c.udpWG.Wait()
				lasted = time.Since(sent)
				h.cleanup()
				if firstAt != 0 && h.tr.wireBytes.Load() == 2*uint64(len(tc.datagram)) {
					break
				}
				if attempt == 5 {
					t.Fatalf("no session of 5 read both datagrams in time: in the last one LastFrameAt was %d ahead of the second, and %d bytes counted in all", firstAt, h.tr.wireBytes.Load())
				}
			}
			if err := h.c.termError(); !errors.Is(err, audiostream.ErrReadTimeout) {
				t.Errorf("termErr = %v, want ErrReadTimeout", err)
			}
			if lasted < readIdle {
				t.Errorf("the session ended %v after the last datagram, want %v or more", lasted, readIdle)
			}
			if h.tr.lastFrameUnixNano.Load() == firstAt {
				t.Error("LastFrameAt is the arrival of the first datagram, want that of the last one")
			}
		})
	}
}

// A datagram from the negotiated peer is processed; one from any other source
// address is dropped before accounting or processing, so an off-path forgery
// cannot count as bandwidth, keep the watchdog alive, or disturb the pipeline.
func TestUDPRecvSourceAddressFilter(t *testing.T) {
	// Accepted: the peer IP defaults to the loopback sender's IP.
	accepted := newRecvHarness(t, harnessOpts{})
	accepted.start()
	accepted.sendRTP(buildTestRTP(96, 10, 10, 0xABCD, []byte{1}))
	if f := accepted.waitFrame(); f.RTPTime != 10 {
		t.Errorf("accepted-peer frame RTPTime = %d, want 10", f.RTPTime)
	}
	if got := accepted.tr.sourceFiltered.Load(); got != 0 {
		t.Errorf("sourceFiltered = %d, want 0 (an accepted-peer datagram is not filtered)", got)
	}
	accepted.stop()

	// Dropped: a TEST-NET peer IP (RFC 5737) the loopback sender cannot match,
	// so its datagram is foreign and must leave no trace but the filtered count.
	dropped := newRecvHarness(t, harnessOpts{peerIP: net.IPv4(192, 0, 2, 1)})
	dropped.start()
	dropped.sendRTP(buildTestRTP(96, 20, 20, 0x1234, []byte{2}))
	// Synchronize on the drop being counted, so the zero-asserts below reflect a
	// datagram that was read and rejected, not one still in flight.
	waitCounter(t, dropped.tr.sourceFiltered.Load, 1, "sourceFiltered")
	select {
	case f := <-dropped.frames:
		t.Fatalf("delivered a frame from a foreign source: %+v", f)
	default:
	}
	if got := dropped.tr.wireBytes.Load(); got != 0 {
		t.Errorf("wireBytes = %d, want 0 (a foreign-source datagram is not bandwidth)", got)
	}
	if got := dropped.tr.ssrcResets.Load(); got != 0 {
		t.Errorf("ssrcResets = %d, want 0 (a foreign-source datagram must not disturb the pipeline)", got)
	}
	if got := dropped.tr.packets.Load(); got != 0 {
		t.Errorf("packets = %d, want 0", got)
	}
	if got := dropped.tr.malformed.Load(); got != 0 {
		t.Errorf("malformed = %d, want 0 (a foreign-source datagram is dropped before the parse)", got)
	}
	// Stats surfaces the per-track counter under the track ID.
	if got := dropped.c.Stats().Tracks[0].SourceFiltered; got != 1 {
		t.Errorf("Stats SourceFiltered = %d, want 1", got)
	}
	dropped.stop()
}

// A discard track's RTP receiver counts a foreign-source datagram as filtered,
// dropping it before wire or packet accounting, exactly as the active receiver
// does: the source-address filter guards every UDP receive path.
func TestUDPDiscardReceiverSourceAddressFilterCounts(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{peerIP: net.IPv4(192, 0, 2, 1)})
	h.tr.discard = true
	h.startTracks()

	h.sendRTP(buildTestRTP(96, 1, 1, 0xABCDEF01, []byte{1, 2, 3, 4}))
	waitCounter(t, h.tr.sourceFiltered.Load, 1, "sourceFiltered")
	if got := h.tr.wireBytes.Load(); got != 0 {
		t.Errorf("wireBytes = %d, want 0 (a foreign-source datagram is not bandwidth)", got)
	}
	if got := h.tr.packets.Load(); got != 0 {
		t.Errorf("packets = %d, want 0 (a foreign-source datagram is dropped before the shape check)", got)
	}
	h.stop()
}

// The RTCP receiver counts a foreign-source datagram as filtered, dropping it
// before it can steer the sender-clock mapping or the RR snapshot.
func TestUDPRTCPReceiverSourceAddressFilterCounts(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{peerIP: net.IPv4(192, 0, 2, 1)})
	h.startRTCP()

	// The datagram content is irrelevant: the filter drops it before handleRTCP.
	h.sendRTCP([]byte{0x80, 0xc8, 0x00, 0x00})
	waitCounter(t, h.tr.sourceFiltered.Load, 1, "sourceFiltered")
	h.stop()
}

// A Sender Report that arrives on the RTCP socket reaches the reception state of the
// track.
func TestUDPSenderReport(t *testing.T) {
	const ssrc = 0xABCDEF01
	h := newRecvHarness(t, harnessOpts{})
	h.startRTCP()
	h.sendRTCP(senderReportFrom(ssrc))
	waitCounter(t, func() uint64 { return uint64(h.tr.reception().ssrc) }, ssrc, "SSRC of the report")
	h.stop()
}

// A discard track's RTP receiver counts wireBytes for every datagram from the
// peer but counts a packet only for a shape-valid one (a full RTP header and
// version 2), matching the TCP discard branch. Nothing is depacketized, so no
// frame is delivered.
func TestUDPDiscardReceiverCountsWireAndShape(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{})
	h.tr.discard = true
	h.startTracks()

	// Shape-valid: version 2 and a full header, so it counts as a packet.
	valid := buildTestRTP(96, 1, 1, 0xABCDEF01, []byte{1, 2, 3, 4})
	// Shape-invalid (too short): under rtp.HeaderSize, so wire traffic but not a
	// packet.
	short := []byte{0x80, 0x00, 0x00}
	// Shape-invalid (wrong version): long enough but version bits are 0, not 2.
	wrongVersion := make([]byte, rtp.HeaderSize+2)
	wantWire := uint64(len(valid) + len(short) + len(wrongVersion))

	h.sendRTP(valid)
	h.sendRTP(short)
	h.sendRTP(wrongVersion)

	waitCounter(t, h.tr.wireBytes.Load, wantWire, "wireBytes")
	if got := h.tr.packets.Load(); got != 1 {
		t.Errorf("packets = %d, want 1 (only the shape-valid datagram counts)", got)
	}
	if got := h.tr.malformed.Load(); got != 0 {
		t.Errorf("malformed = %d, want 0 (a discard track never parses, so never reports malformed)", got)
	}
	select {
	case f := <-h.frames:
		t.Fatalf("discard receiver delivered a frame: %+v", f)
	default:
	}
	h.stop()
}

// A session of discarded tracks only is watched like any other: with the peer silent, it
// ends with ErrReadTimeout.
func TestUDPDiscardReceiverRTPWatchdogTimeout(t *testing.T) {
	h := newRecvHarness(t, harnessOpts{readIdle: 60 * time.Millisecond, playing: true})
	h.tr.discard = true
	h.startTracks()

	h.c.udpWG.Wait()
	if err := h.c.termError(); !errors.Is(err, audiostream.ErrReadTimeout) {
		t.Errorf("termErr = %v, want ErrReadTimeout", err)
	}
	h.cleanup()
}

// A delivered track that goes quiet ends the session, whatever another track receives. A
// discarded one that goes quiet does not, as long as there is a delivered one.
func TestUDPQuietTrack(t *testing.T) {
	const readIdle = 200 * time.Millisecond
	for _, tc := range []struct {
		name    string
		discard bool
	}{{"next to a discarded one", true}, {"next to a delivered one", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRecvHarness(t, harnessOpts{readIdle: readIdle, playing: true})
			other := newRecvHarness(t, harnessOpts{})
			other.tr.id, other.tr.discard = 1, tc.discard
			h.c.tracks = append(h.c.tracks, other.tr)
			h.c.media[1] = other.m
			release := make(chan struct{})
			h.c.cfg.OnFrame = func(f audiostream.Frame) {
				if f.TrackID == 0 {
					<-release
				}
			}
			packet := buildTestRTP(96, 1, 1, 0xABCD, []byte{1})
			if tc.discard {
				h.sendRTP(packet)
			}
			h.startTracks()
			if tc.discard {
				// The time in the callback does not count as silence, also on a slow
				// machine, so only the discarded track could end the session here.
				time.Sleep(3 * readIdle)
				if err := h.c.termError(); err != nil {
					t.Errorf("termErr = %v while only the discarded track is quiet, want none", err)
				}
			}
			close(release)

			for deadline := time.Now().Add(10 * time.Second); h.c.termError() == nil; time.Sleep(readIdle / 20) {
				if time.Now().After(deadline) {
					h.stop()
					t.Fatal("the session goes on although a delivered track is quiet")
				}
				_, _ = other.send.Write(packet) // fails once the session has ended
			}
			h.c.udpWG.Wait()
			if err := h.c.termError(); !errors.Is(err, audiostream.ErrReadTimeout) {
				t.Errorf("termErr = %v, want ErrReadTimeout", err)
			}
			h.cleanup()
			_ = other.send.Close()
			_ = other.remote.Close()
		})
	}
}
