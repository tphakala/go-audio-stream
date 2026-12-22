package rtsp

import (
	"math"
	"runtime"
	"strings"
	"sync"
	"testing"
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
