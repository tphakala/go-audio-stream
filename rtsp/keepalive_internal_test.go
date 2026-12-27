package rtsp

import (
	"bytes"
	"io"
	"log/slog"
	"math"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// dlsrUnits is the DLSR conversion the Receiver Report builder uses. The field
// is 32 bits in units of 1/65536 s, so it saturates rather than wrapping: a
// single Sender Report followed by a long silence used to read back as a much
// shorter delay.
func TestDLSRUnits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		elapsed time.Duration
		want    uint32
	}{
		{name: "zero", elapsed: 0, want: 0},
		{name: "negative clock step", elapsed: -time.Second, want: 0},
		{name: "one second", elapsed: time.Second, want: 1 << 16},
		{name: "half second", elapsed: 500 * time.Millisecond, want: 1 << 15},
		{name: "ten seconds", elapsed: 10 * time.Second, want: 10 << 16},
		{name: "just under the field width", elapsed: (maxDLSRSeconds - 1) * time.Second, want: (maxDLSRSeconds - 1) << 16},
		{name: "at the field width", elapsed: maxDLSRSeconds * time.Second, want: math.MaxUint32},
		{name: "a day", elapsed: 24 * time.Hour, want: math.MaxUint32},
		{name: "past the shift overflow", elapsed: 100 * time.Hour, want: math.MaxUint32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := dlsrUnits(tc.elapsed); got != tc.want {
				t.Errorf("dlsrUnits(%v) = %d, want %d", tc.elapsed, got, tc.want)
			}
		})
	}
	// Monotonic within the representable range: a longer wait must never read
	// back as a shorter delay, which is exactly what the old shift did.
	prev := uint32(0)
	for _, d := range []time.Duration{time.Second, time.Minute, time.Hour, 5 * time.Hour, 18 * time.Hour} {
		got := dlsrUnits(d)
		if got < prev {
			t.Errorf("dlsrUnits(%v) = %d, lower than the previous %d", d, got, prev)
		}
		prev = got
	}
}

// receiveFrom folds one RTP packet of ssrc into tr, as both transports do.
func receiveFrom(t *testing.T, c *Client, tr *track, ssrc uint32, seq uint16) {
	t.Helper()
	pkt, err := rtp.ParsePacket(buildTestRTP(96, seq, 0, ssrc, []byte{1}))
	if err != nil {
		t.Errorf("parse packet: %v", err)
		return
	}
	c.process(tr, pkt, time.Now())
}

// senderReportFrom returns a Sender Report whose LSR is the reporting SSRC, so a
// Receiver Report shows whose report it answers.
func senderReportFrom(ssrc uint32) []byte {
	sr := rtp.SenderReport{SSRC: ssrc, NTPTimestamp: uint64(ssrc) << 16}
	return sr.Marshal()
}

// Everything in a Receiver Report is about the source the track receives now. The
// steps build on each other.
func TestReceiverReportDescribesCurrentSource(t *testing.T) {
	t.Parallel()
	const first, second, foreign = 0xAAAA, 0xBBBB, 0xCCCC
	tr := &track{kind: deliverRaw, clockRate: 8000, sdpPayloadType: payloadTypeUnknown}
	c := &Client{}
	at := time.Now()
	check := func(when string, want rtp.ReportBlock) {
		t.Helper()
		if got := tr.buildReceiverReport(1, at.Add(2*time.Second)).Blocks[0]; got != want {
			t.Errorf("%s: report %+v, want %+v", when, got, want)
		}
	}

	c.handleRTCP(tr, senderReportFrom(foreign), at)
	receiveFrom(t, c, tr, first, 10)
	check("after another source reported first", rtp.ReportBlock{SSRC: first, HighestSequence: 10})

	c.handleRTCP(tr, senderReportFrom(first), at)
	receiveFrom(t, c, tr, first, 14)
	check("one source with loss", rtp.ReportBlock{
		SSRC: first, HighestSequence: 14, CumulativeLost: 3, LastSR: first, DelaySinceLastSR: 2 << 16,
	})

	c.cfg.OnFrame = func(audiostream.Frame) {
		check("inside the first callback of a new source", rtp.ReportBlock{SSRC: second, HighestSequence: 500})
	}
	receiveFrom(t, c, tr, second, 500)
	c.cfg.OnFrame = nil
	c.handleRTCP(tr, senderReportFrom(first), at)
	check("after a late report from the old source", rtp.ReportBlock{SSRC: second, HighestSequence: 500})
	c.handleRTCP(tr, senderReportFrom(second), at)
	check("after the new source reported", rtp.ReportBlock{
		SSRC: second, HighestSequence: 500, LastSR: second, DelaySinceLastSR: 2 << 16,
	})

	// 0 is an SSRC like any other, not the lack of one.
	receiveFrom(t, c, tr, 0, 700)
	c.handleRTCP(tr, senderReportFrom(foreign), at)
	check("SSRC 0 after a foreign report", rtp.ReportBlock{HighestSequence: 700})

	// Without a monotonic reading a wall-clock step would change the delay.
	// time.Time exposes it only through String.
	c.handleRTCP(tr, senderReportFrom(0), at)
	if s := tr.reception().lastSRAt.String(); !strings.Contains(s, " m=") {
		t.Errorf("Sender Report time %q has no monotonic reading", s)
	}

	tr = &track{kind: deliverRaw, clockRate: 8000, sdpPayloadType: payloadTypeUnknown}
	c.handleRTCP(tr, senderReportFrom(first), at)
	receiveFrom(t, c, tr, first, 10)
	check("a report ahead of its own source's media", rtp.ReportBlock{
		SSRC: first, HighestSequence: 10, LastSR: first, DelaySinceLastSR: 2 << 16,
	})
}

// Over UDP the media, the Sender Reports and the Receiver Reports of a track run on
// three goroutines. A report built while the source changes must still describe one
// source.
func TestReceiverReportDuringSourceChange(t *testing.T) {
	t.Parallel()
	tr := &track{kind: deliverRaw, clockRate: 8000, sdpPayloadType: payloadTypeUnknown}
	c := &Client{}
	// Each source also uses its SSRC as sequence number, so a mixed report shows.
	sources := []uint32{0x1111, 0x2222}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	alternate := func(f func(ssrc uint32)) {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					f(sources[i/4%2]) // long enough for a source to get its own report
					runtime.Gosched()
				}
			}
		})
	}
	alternate(func(ssrc uint32) { receiveFrom(t, c, tr, ssrc, uint16(ssrc)) })
	alternate(func(ssrc uint32) { c.handleRTCP(tr, senderReportFrom(ssrc), time.Now()) })

	answered := false
	for start := time.Now(); time.Since(start) < 50*time.Millisecond || !answered && time.Since(start) < 5*time.Second; {
		b := tr.buildReceiverReport(1, time.Now()).Blocks[0]
		if b.HighestSequence != 0 && b.HighestSequence != b.SSRC || b.LastSR != 0 && b.LastSR != b.SSRC {
			t.Errorf("report mixes two sources: %+v", b)
			break
		}
		answered = answered || b.LastSR != 0
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()
	if !answered && !t.Failed() {
		t.Error("no report answered a Sender Report, so none could mix two sources")
	}
}

// reportingClient returns a Client whose tracks each got a Sender Report just now, and
// the peer's end of its connection. A write blocks until the peer reads.
func reportingClient(t *testing.T, tracks int) (*Client, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() { _, _ = conn.Close(), peer.Close() })
	c := &Client{conn: conn, cfg: Config{Timeout: 10 * time.Second}, closing: make(chan struct{})}
	for id := range tracks {
		c.tracks = append(c.tracks, &track{id: id, rtcpChannel: 2*id + 1, rr: reception{media: true, lastSR: 1, lastSRAt: time.Now()}})
	}
	return c, peer
}

// reportLen is the length of an interleaved Receiver Report with one block.
const reportLen = 36

// readReportDelay reads one interleaved Receiver Report and returns its delay since
// the last Sender Report.
func readReportDelay(t *testing.T, peer net.Conn) time.Duration {
	t.Helper()
	buf := make([]byte, reportLen)
	_ = peer.SetReadDeadline(time.Now().Add(time.Minute))
	if _, err := io.ReadFull(peer, buf); err != nil {
		t.Fatal(err)
	}
	frame, _, err := ParseInterleaved(buf)
	if err != nil {
		t.Fatalf("%v in % x", err, buf)
	}
	_, block := decodeReceiverReport(t, frame.Payload)
	return time.Duration(block.DelaySinceLastSR) * time.Second >> 16
}

// The write of the first track's report can block, so the second one must take its
// time after that.
func TestReceiverReportDelayPerTrack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, peer := reportingClient(t, 2)
		time.Sleep(time.Second)
		go c.sendReceiverReports()
		time.Sleep(4 * time.Second)
		for i, want := range []time.Duration{time.Second, 5 * time.Second} {
			if got := readReportDelay(t, peer); got != want {
				t.Errorf("track %d: delay = %v, want %v", i, got, want)
			}
		}
	})
}

// When a write times out in the middle of a message, its rest goes out ahead of the
// next one. Without that the server would take the next message for the rest. The
// next report takes its time after the rest is sent, since that can block too.
func TestPartialWriteIsFinished(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, peer := reportingClient(t, 1)
		const head = 10
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			c.sendReceiverReports() // times out after 10 s
			c.sendReceiverReports() // times out after 20 s, before the rest is sent
			c.sendReceiverReports()
		}()
		if _, err := io.ReadFull(peer, make([]byte, head)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(24 * time.Second)
		if _, err := io.ReadFull(peer, make([]byte, reportLen-head)); err != nil {
			t.Fatal(err)
		}
		if got := readReportDelay(t, peer); got != 24*time.Second {
			t.Errorf("delay = %v, want 24s", got)
		}
		<-sent
	})
}

// Whatever is sent next finishes a half-sent message first, also when that takes more
// than one write. A message of which nothing was sent is not kept.
func TestNextMessageFinishesPartialWrite(t *testing.T) {
	t.Parallel()
	const uri = "rtsp://cam/s"
	for _, tc := range []struct {
		name string
		send func(c *Client)
		want string
	}{
		{"message", func(c *Client) { _ = c.writeMessage([]byte("RTSP/1.0 200 OK")) }, "RTSP/1.0 200 OK"},
		{"request", func(c *Client) {
			_ = c.writeAuthorizedRequest(&Request{Method: methodDescribe, URL: uri, CSeq: 1})
		}, "DESCRIBE " + uri},
		{"keepalive", (*Client).sendKeepalive, "OPTIONS " + uri},
		{"TEARDOWN", (*Client).sendTeardownBestEffort, "TEARDOWN " + uri},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, peer := reportingClient(t, 0)
				c.baseURL = uri
				sent := make(chan struct{})
				go func() {
					defer close(sent)
					// Each of these times out after 10 s.
					_ = c.writeMessage([]byte("unread"))
					_ = c.writeMessage([]byte("half-sent"))
					_ = c.writeMessage([]byte("behind the rest"))
					tc.send(c)
				}()
				read := func(want string) {
					t.Helper()
					buf := make([]byte, len(want))
					_ = peer.SetReadDeadline(time.Now().Add(time.Second))
					if n, err := io.ReadFull(peer, buf); err != nil || string(buf) != want {
						t.Fatalf("read %q, %v, want %q", buf[:n], err, want)
					}
				}
				time.Sleep(11 * time.Second)
				read("half")
				time.Sleep(10 * time.Second)
				read("-s")
				time.Sleep(10 * time.Second)
				read("ent" + tc.want)
				_ = peer.Close()
				<-sent
			})
		})
	}
}

// A step back of the sender's clock drops the old clock's mapping and nothing else: a
// Receiver Report still answers the last Sender Report, and a mapping of the new clock
// that came ahead of its first packet stays.
func TestClockStepDropsOnlyOldClock(t *testing.T) {
	t.Parallel()
	const ssrc = 0xAAAA
	tr := &track{kind: deliverRaw, clockRate: 8000, sdpPayloadType: payloadTypeUnknown, stream: rtp.Stream{ClockRate: 8000}}
	c := &Client{tracks: []*track{tr}}
	at := time.Now()
	receive := func(seq uint16, ts uint32) {
		c.process(tr, rtp.Packet{Header: rtp.Header{PayloadType: 96, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc}, Payload: []byte{1}}, at)
	}
	report := func(ts uint32) {
		sr := rtp.SenderReport{SSRC: ssrc, NTPTimestamp: ssrc << 16, RTPTimestamp: ts}
		c.handleRTCP(tr, sr.Marshal(), at)
	}
	valid := func() bool { return c.Stats().Tracks[0].SenderClock.Valid }

	receive(1, 9_000_000)
	report(9_000_000)
	receive(2, 5_000_000)
	if valid() {
		t.Error("SenderClock of the old clock is still valid after the step")
	}
	want := rtp.ReportBlock{SSRC: ssrc, HighestSequence: 2, LastSR: ssrc, DelaySinceLastSR: 2 << 16}
	if got := tr.buildReceiverReport(1, at.Add(2*time.Second)).Blocks[0]; got != want {
		t.Errorf("report %+v after the step, want %+v", got, want)
	}
	report(1_000_000)
	receive(3, 1_000_000)
	if !valid() {
		t.Error("SenderClock of the new clock is gone after its first packet")
	}
	// Sequence numbers that start over a little back look late, but the step counts.
	receive(2, 500_000)
	if valid() {
		t.Error("SenderClock is still valid after a step on a late packet")
	}
}

// A run of failed keepalives and Receiver Reports logs one warning, and the next run
// another one. A write that the shutdown interrupts logs none.
func TestFailedWritesLogOncePerRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, peer := reportingClient(t, 2)
		c.baseURL = "rtsp://cam/s"
		var log bytes.Buffer
		c.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
		wantWarnings := func(when string, want int) {
			t.Helper()
			if got := strings.Count(log.String(), "level=WARN"); got != want {
				t.Errorf("%s: %d warnings, want %d:\n%s", when, got, want, log.String())
			}
		}
		// The peer reads for a second, which lets one write through.
		read := func() {
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			go func() { _, _ = io.Copy(io.Discard, peer) }()
			c.sendKeepalive()
			time.Sleep(2 * time.Second)
		}

		c.unsent = []byte("rest")
		c.sendReceiverReports() // the rest times out for both
		wantWarnings("the rest of a message", 1)
		read()
		c.sendReceiverReports() // both time out
		wantWarnings("reports", 2)
		c.sendKeepalive()
		wantWarnings("the same run", 2)
		read()
		c.sendKeepalive()
		wantWarnings("a keepalive", 3)
		read()
		go func() {
			time.Sleep(time.Second)
			_ = c.Close()
		}()
		c.sendKeepalive()
		wantWarnings("shutdown", 3)
	})
}

// A snapshot never shows the clock of a new source with the reset count from before it.
// Source n reports the RTP timestamp n, so the count can only be ahead of the timestamp.
func TestStatsNewClockHasNewResetCount(t *testing.T) {
	t.Parallel()
	tr := &track{kind: deliverRaw, clockRate: 8000, sdpPayloadType: payloadTypeUnknown}
	c := &Client{tracks: []*track{tr}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := range uint32(100_000) {
			receiveFrom(t, c, tr, n, 1)
			sr := rtp.SenderReport{SSRC: n, NTPTimestamp: 1 << 32, RTPTimestamp: n}
			c.handleRTCP(tr, sr.Marshal(), time.Now())
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		if s := c.Stats().Tracks[0]; uint64(s.SenderClock.RTPTime) > s.SSRCResets {
			t.Errorf("clock of source %d with %d SSRC resets", s.SenderClock.RTPTime, s.SSRCResets)
			break
		}
	}
	<-done
}
