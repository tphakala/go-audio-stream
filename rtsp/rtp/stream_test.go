package rtp_test

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

func hdr(seq uint16, ts, ssrc uint32) rtp.Header {
	return rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc}
}

func TestStreamInOrder(t *testing.T) {
	t.Parallel()
	var s rtp.Stream
	if u := s.Observe(hdr(100, 1000, 1)); u.Gap != 0 || u.SSRCReset || u.Timestamp != 1000 {
		t.Errorf("first = %+v", u)
	}
	if u := s.Observe(hdr(101, 2000, 1)); u.Gap != 0 || u.Timestamp != 2000 {
		t.Errorf("second = %+v", u)
	}
	// Two packets skipped (102, 103): gap of 2.
	if u := s.Observe(hdr(104, 5000, 1)); u.Gap != 2 {
		t.Errorf("gap = %d, want 2", u.Gap)
	}
	if st := s.Stats(); st.SeqGaps != 2 || st.Received != 3 {
		t.Errorf("stats = %+v", st)
	}
}

func TestStreamSeqWrap(t *testing.T) {
	t.Parallel()
	var s rtp.Stream
	s.Observe(hdr(65535, 0, 7))
	u := s.Observe(hdr(0, 160, 7)) // wraps 65535 -> 0, in order
	if u.Gap != 0 || u.Duplicate {
		t.Errorf("wrap = %+v, want gap 0, not duplicate", u)
	}
	if st := s.Stats(); (st.ExtendedHighestSeq>>16) != 1 || uint16(st.ExtendedHighestSeq) != 0 {
		t.Errorf("extended highest seq = %#x, want cycle 1 seq 0", st.ExtendedHighestSeq)
	}
}

func TestStreamTimestampUnwrap(t *testing.T) {
	t.Parallel()
	var s rtp.Stream
	s.Observe(hdr(1, 0xFFFFFF00, 7))
	u := s.Observe(hdr(2, 0x00000100, 7)) // +0x200 across the 32-bit wrap
	if u.Timestamp != 0x100000100 {
		t.Errorf("unwrapped ts = %#x, want 0x100000100", u.Timestamp)
	}
}

func TestStreamDuplicate(t *testing.T) {
	t.Parallel()
	var s rtp.Stream
	s.Observe(hdr(10, 100, 7))
	s.Observe(hdr(11, 200, 7))
	if u := s.Observe(hdr(11, 200, 7)); !u.Duplicate || u.Gap != 0 {
		t.Errorf("duplicate = %+v", u)
	}
	if st := s.Stats(); st.Duplicates != 1 {
		t.Errorf("duplicates = %d, want 1", st.Duplicates)
	}
}

func TestStreamSSRCReset(t *testing.T) {
	t.Parallel()
	var s rtp.Stream
	s.Observe(hdr(100, 1000, 1))
	u := s.Observe(hdr(5, 50, 2)) // new SSRC
	if !u.SSRCReset || u.Gap != 0 || u.Timestamp != 50 {
		t.Errorf("ssrc reset = %+v", u)
	}
	if st := s.Stats(); st.SSRCResets != 1 {
		t.Errorf("ssrc resets = %d, want 1", st.SSRCResets)
	}
}

func TestObserveBackwardTimestampBeforeStreamStartClampsToZero(t *testing.T) {
	t.Parallel()
	// The running 64-bit timestamp starts at the first packet's raw
	// 32-bit value, so a stream that begins just after a timestamp wrap
	// can receive a duplicate from just before it. That step reaches
	// back further than everything accumulated so far, and an unsigned
	// subtraction would report it as a timestamp near 2^64 instead of
	// one near the start of the stream.
	var s rtp.Stream

	first := s.Observe(rtp.Header{SSRC: 1, SequenceNumber: 100, Timestamp: 100})
	if first.Timestamp != 100 {
		t.Fatalf("first Timestamp = %d, want 100", first.Timestamp)
	}

	// 396 ticks before the first packet, having wrapped past zero.
	const beforeWrap = uint32(4294966900)
	got := s.Observe(rtp.Header{SSRC: 1, SequenceNumber: 99, Timestamp: beforeWrap})

	if !got.Duplicate {
		t.Errorf("Duplicate = false, want true for a backward sequence step")
	}
	if got.Timestamp != 0 {
		t.Errorf("Timestamp = %d, want 0 (clamped, not an unsigned underflow)", got.Timestamp)
	}
	if got.Timestamp > 1<<32 {
		t.Errorf("Timestamp = %d underflowed past the 32-bit range", got.Timestamp)
	}
}

// A clock that steps back for good keeps the timeline going from the first packet
// after the step. One bad stamp, jitter, late packets and the usual decode order leave
// every later stamp where it belongs.
func TestObserveClockStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		stamps []int64
		want   []uint64 // nil for the stamps unchanged
		seq    []uint16 // nil for 1, 2, 3 and so on
		ssrc   []uint32 // nil for the same one throughout
		clock  int      // 0 for 1000 Hz
	}{
		{
			name:   "to before the first stamp",
			stamps: []int64{5000, 5020, 5040, 100, 120, 140},
			want:   []uint64{5000, 5020, 5040, 5060, 5080, 5100},
		},
		{
			name:   "to after the first stamp, soon after a silence",
			stamps: []int64{0, 20, 9000, 9020, 5000, 5020},
			want:   []uint64{0, 20, 9000, 9020, 9040, 9060},
		},
		{
			name:   "twice",
			stamps: []int64{9000, 9020, 5000, 5020, 1000, 1020},
			want:   []uint64{9000, 9020, 9040, 9060, 9080, 9100},
		},
		{
			name:   "by almost half the range",
			stamps: []int64{1000, 1020, 1040 - 1<<31, 1060 - 1<<31},
			want:   []uint64{1000, 1020, 1040, 1060},
		},
		{
			name:   "sequence numbers restart",
			seq:    []uint16{300, 301, 1, 2, 3},
			stamps: []int64{9000, 9020, 0, 20, 40},
			want:   []uint64{9000, 9020, 9040, 9060, 9080},
		},
		{
			name:   "one packet a second",
			stamps: []int64{90000, 91000, 92000, 1000, 2000, 3000},
			want:   []uint64{90000, 91000, 92000, 92000, 93000, 94000},
		},
		{
			name:   "one packet a second on a clock of 1 Hz, where half a second is no whole tick",
			stamps: []int64{10, 11, 12, 0, 1, 2},
			want:   []uint64{10, 11, 12, 12, 13, 14},
			clock:  1,
		},
		{
			name:   "after a unit in two packets",
			stamps: []int64{9000, 9020, 9020, 100, 120},
			want:   []uint64{9000, 9020, 9020, 9040, 9060},
		},
		{
			name:   "back to the old clock after more than half a second",
			stamps: []int64{9000, 9020, 100, 400, 700, 9100},
			want:   []uint64{9000, 9020, 9040, 9340, 9640, 18040},
		},
		{
			name:   "late packet from before the latest step",
			seq:    []uint16{10, 11, 13, 14, 15, 12, 16},
			stamps: []int64{9000, 9020, 5000, 5300, 5600, 9040, 5620},
			want:   []uint64{9000, 9020, 9040, 9340, 9640, 9040, 9660},
		},
		{
			name:   "repeated late packet from before the step",
			seq:    []uint16{20000, 20002, 1, 20001, 2, 26, 27, 20001, 28},
			stamps: []int64{9000, 9040, 0, 9020, 20, 500, 520, 9020, 540},
			want:   []uint64{9000, 9040, 9080, 9020, 9100, 9580, 9600, 9020, 9620},
		},
		{
			name:   "late packet nearer to the last pre-step stamp",
			seq:    []uint16{299, 300, 150, 240, 301},
			stamps: []int64{10000, 10020, 7020, 8820, 10040},
			want:   []uint64{10000, 10020, 10040, 8820, 10040},
		},
		{
			name:   "late packets after a sequence restart stay on the new clock",
			seq:    []uint16{121, 122, 1, 11, 60, 122, 123},
			stamps: []int64{9000, 9020, 0, 200, 1180, 2420, 2440},
			want:   []uint64{9000, 9020, 9040, 9240, 10220, 11460, 11480},
		},
		{
			name:   "decode order is unchanged",
			seq:    []uint16{1, 3, 2, 4, 5},
			stamps: []int64{0, 1000, 4000, 2000, 3000},
			want:   []uint64{0, 1000, 4000, 2000, 3000},
		},
		{
			name:   "new SSRC clears remembered pre-step stamp",
			seq:    []uint16{1, 2, 3, 4, 5, 1, 2, 1, 3},
			ssrc:   []uint32{7, 7, 7, 7, 7, 8, 8, 8, 8},
			stamps: []int64{9000, 9020, 5000, 5020, 1000, 1000, 1020, 5020, 1040},
			want:   []uint64{9000, 9020, 9040, 9060, 9080, 1000, 1020, 5020, 1040},
		},
		{
			name:   "a late packet after the step",
			seq:    []uint16{10, 11, 13, 12, 14, 15},
			stamps: []int64{9000, 9020, 5000, 9040, 5020, 5040},
			want:   []uint64{9000, 9020, 9040, 9040, 9060, 9080},
		},
		{
			name:   "a late packet before the step",
			seq:    []uint16{29, 30, 10, 31, 32},
			stamps: []int64{9380, 9400, 9000, 100, 120},
			want:   []uint64{9380, 9400, 9000, 9420, 9440},
		},
		{
			name:   "several late packets",
			seq:    []uint16{59, 60, 10, 25, 40, 61},
			stamps: []int64{9980, 10000, 9000, 9300, 9600, 10020},
		},
		{
			name:   "a packet 100 late",
			seq:    []uint16{200, 201, 101, 202, 203},
			stamps: []int64{9000, 9020, 7020, 9040, 9060},
		},
		{
			name:   "sequence numbers restart 101 back",
			seq:    []uint16{200, 201, 100, 101, 102},
			stamps: []int64{9000, 9020, 0, 20, 40},
			want:   []uint64{9000, 9020, 9040, 9060, 9080},
		},
		{
			name:   "bad stamp back on three packets",
			stamps: []int64{9000, 9020, 40, 40, 40, 9060, 9080},
			want:   []uint64{9000, 9020, 9040, 9040, 9040, 9060, 9080},
		},
		{
			name:   "two different bad stamps back",
			stamps: []int64{9000, 9020, 5000, 100, 9080},
			want:   []uint64{9000, 9020, 9040, 9060, 9080},
		},
		{
			name:   "bad stamp back, then a loss",
			stamps: []int64{9000, 9020, 40, 11000, 11020},
			want:   []uint64{9000, 9020, 9040, 11000, 11020},
		},
		{
			name:   "bad stamp back, the next one early",
			stamps: []int64{9000, 9020, 8480, 8970, 9060},
			want:   []uint64{9000, 9020, 9040, 8970, 9060},
		},
		{
			name:   "bad stamp ahead",
			stamps: []int64{0, 20, 70000, 60, 80},
		},
		{
			name:   "bad stamp a little ahead, the next one early",
			stamps: []int64{9000, 9020, 9480, 8960, 9080},
		},
		{
			name:   "bad first stamp",
			stamps: []int64{70000, 20, 40, 60},
			want:   []uint64{70000, 70000, 70020, 70040},
		},
		{
			name:   "half a second of jitter",
			stamps: []int64{9000, 9500, 9000, 9040},
		},
		{
			name:   "decode order, 5 pictures a second",
			stamps: []int64{0, 1600, 800, 400, 200, 600, 1200, 1000, 1400, 3200, 2400},
		},
		{
			name:   "decode order, one picture a second",
			stamps: []int64{0, 4000, 1000, 2000, 3000, 8000, 5000},
		},
		{
			name:   "a new SSRC during a step",
			seq:    []uint16{1, 2, 3, 1, 2, 3},
			ssrc:   []uint32{7, 7, 7, 8, 8, 8},
			stamps: []int64{9000, 9020, 40, 9040, 60, 80},
			want:   []uint64{9000, 9020, 9040, 9040, 9040, 9060},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := rtp.Stream{ClockRate: cmp.Or(tc.clock, 1000)}
			got := make([]uint64, len(tc.stamps))
			want := tc.want
			for i, ts := range tc.stamps {
				seq, ssrc := uint16(i+1), uint32(7)
				if tc.seq != nil {
					seq = tc.seq[i]
				}
				if tc.ssrc != nil {
					ssrc = tc.ssrc[i]
				}
				got[i] = s.Observe(hdr(seq, uint32(ts), ssrc)).Timestamp
				if tc.want == nil {
					want = append(want, uint64(ts))
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("Timestamp = %v, want %v", got, want)
			}
		})
	}
}

func TestObserveLatePacketDoesNotMoveTimeline(t *testing.T) {
	t.Parallel()
	s := rtp.Stream{ClockRate: 1000}
	for _, h := range []rtp.Header{
		hdr(200, 9000, 7),
		hdr(201, 9020, 7),
		hdr(203, 9040, 7), // one sequence number was skipped
	} {
		u := s.Observe(h)
		if u.Duplicate || u.Timestamp != uint64(h.Timestamp) {
			t.Fatalf("in-order packet %+v = %+v", h, u)
		}
	}

	late := s.Observe(hdr(103, 7000, 7)) // exactly 100 behind the highest sequence
	if !late.Duplicate || late.Gap != 0 || late.Timestamp != 7000 {
		t.Fatalf("late packet = %+v, want duplicate, no gap, and its old position", late)
	}

	next := s.Observe(hdr(204, 9060, 7))
	if next.Duplicate || next.Gap != 0 || next.Timestamp != 9060 {
		t.Fatalf("packet after late packet = %+v, want in-order position 9060", next)
	}
	if got := s.Stats(); got.SeqGaps != 1 || got.Duplicates != 1 {
		t.Fatalf("stats = %+v, want one gap and one duplicate", got)
	}
}

func TestObservePacketBeyondMaxMisorderIsNotLate(t *testing.T) {
	t.Parallel()
	s := rtp.Stream{ClockRate: 1000}
	for _, h := range []rtp.Header{hdr(200, 9000, 7), hdr(201, 9020, 7), hdr(203, 9040, 7)} {
		s.Observe(h)
	}

	u := s.Observe(hdr(102, 7000, 7)) // 101 behind: duplicate, but no longer late
	if !u.Duplicate || u.Gap != 0 || u.Timestamp != 9060 {
		t.Fatalf("packet beyond max misorder = %+v, want duplicate, no gap, and step placement", u)
	}
}

// Without a clock rate a step back cannot be told from jitter, so the timestamps
// are only unwrapped.
func TestObserveClockStepWithoutClockRate(t *testing.T) {
	t.Parallel()
	for _, clock := range []int{0, -8000} {
		s := rtp.Stream{ClockRate: clock}
		for i, ts := range []uint32{9000, 9020, 5000, 5020} {
			if got := s.Observe(hdr(uint16(i), ts, 7)).Timestamp; got != uint64(ts) {
				t.Errorf("clock rate %d: Timestamp of %d = %d, want it unchanged", clock, ts, got)
			}
		}
	}
}

// One bad stamp of any value, on one to three packets of a jittery stream, moves
// no later stamp. The combinations are too many for a table.
func TestObserveRecoversFromOneBadStamp(t *testing.T) {
	t.Parallel()
	const (
		clock  = 90000
		jitter = clock / 5
		// The raw timestamps wrap soon after the start.
		base = 1<<32 - 7000
	)
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		spacing := []int64{160, 960, 1920, 3600, 45000, 90000}[r.IntN(6)]
		at, run := 2+r.IntN(8), 1+r.IntN(3)
		bad := int64(r.Uint32())
		if r.IntN(2) == 0 { // within 20 seconds
			bad = base + int64(at)*spacing + r.Int64N(40*clock) - 20*clock
		}
		s := rtp.Stream{ClockRate: clock}
		for i := range 20 {
			ts := base + int64(i)*spacing
			switch {
			case i >= at && i < at+run:
				s.Observe(hdr(uint16(i), uint32(bad), 7))
				continue
			case i > 0:
				ts += r.Int64N(2*jitter+1) - jitter
			}
			if got := int64(s.Observe(hdr(uint16(i), uint32(ts), 7)).Timestamp); got != ts {
				t.Fatalf("spacing %d, stamp %d on %d packets from %d: packet %d at %d, want %d",
					spacing, bad, run, at, i, got, ts)
			}
		}
	}
}
