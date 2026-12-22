package rtp

// Stream maintains per-track RTP reception state: sequence continuity
// with wraparound, 64-bit timestamp unwrap, and SSRC-change detection.
// It is not safe for concurrent use; the RTSP client drives it from its
// single reader goroutine. The zero value is ready to use.
type Stream struct {
	init    bool
	ssrc    uint32
	lastSeq uint16
	cycles  uint16
	lastTS  uint32
	ts64    uint64
	// early is set while the last accepted packet was stamped before the start of
	// the 64-bit timeline, and earlyTS is that stamp. ts64 and lastTS keep the
	// position before it until the next packet shows whether the sender meant it.
	early   bool
	earlyTS uint32

	received   uint64
	seqGaps    uint64
	duplicates uint64
	ssrcResets uint64
}

// Update reports what one observed packet implies for a Stream.
type Update struct {
	// Gap is the number of packets lost immediately before this packet:
	// 0 for the first packet, an in-order successor, or a duplicate or
	// reordered packet; N when N sequence numbers were skipped.
	Gap uint64
	// Timestamp is the 64-bit unwrapped RTP timestamp. It starts at the first
	// packet's raw value, and a stamp from before that timeline's 0 is reported
	// as 0. The next packet decides what follows: a later stamp that is still
	// before 0 means the sender's clock stepped back, and the timeline goes on
	// from there, while any other stamp leaves the timeline as it was.
	Timestamp uint64
	// SSRCReset is true when this packet began a new SSRC and the Stream
	// reset its sequence and timestamp state.
	SSRCReset bool
	// Duplicate is true when the sequence number did not advance (a
	// duplicate or an old reordered packet). The caller may still use the
	// packet; over in-order TCP transport this is rare.
	Duplicate bool
}

// Observe folds one parsed header into the Stream and reports the loss,
// timing, and SSRC implications. It updates the Stream's cumulative
// counters.
func (s *Stream) Observe(h Header) Update {
	s.received++

	if !s.init {
		s.init = true
		s.ssrc = h.SSRC
		s.lastSeq = h.SequenceNumber
		s.lastTS = h.Timestamp
		s.ts64 = uint64(h.Timestamp)
		return Update{Timestamp: s.ts64}
	}

	if h.SSRC != s.ssrc {
		s.ssrc = h.SSRC
		s.lastSeq = h.SequenceNumber
		s.cycles = 0
		s.lastTS = h.Timestamp
		s.ts64 = uint64(h.Timestamp)
		s.early = false
		s.seqGaps = 0
		s.ssrcResets++
		return Update{Timestamp: s.ts64, SSRCReset: true}
	}

	d := h.SequenceNumber - s.lastSeq // uint16, wraps
	var gap uint64
	dup := false
	switch {
	case d == 0:
		// Same sequence number: a duplicate.
		dup = true
	case d < 0x8000:
		// Forward within half the sequence space: the in-order case.
		gap = uint64(d) - 1
		if h.SequenceNumber < s.lastSeq {
			s.cycles++
		}
		s.lastSeq = h.SequenceNumber
	default:
		// d >= 0x8000: a backward step, an old or reordered packet. Over
		// in-order TCP transport this is a genuine duplicate or a rare
		// reorder, so it does not advance the sequence view and is never
		// counted as tens of thousands of lost packets.
		dup = true
	}

	s.seqGaps += gap
	ts, early := s.extendTS(h.Timestamp)
	switch {
	case dup:
		s.duplicates++
	case early && (!s.early || int32(h.Timestamp-s.earlyTS) <= 0):
		// Either one bad stamp or a clock that stepped back for good. Only a later
		// stamp than this one, still before the start, shows the second, so keep the
		// position that the sender returns to after a bad stamp.
		s.early, s.earlyTS = true, h.Timestamp
	case early:
		// The clock did step back: the timeline goes on from that stamp, at 0.
		s.early, s.ts64, s.lastTS = false, 0, s.earlyTS
		ts, _ = s.extendTS(h.Timestamp)
		s.ts64, s.lastTS = ts, h.Timestamp
	default:
		s.early, s.ts64, s.lastTS = false, ts, h.Timestamp
	}
	return Update{Gap: gap, Timestamp: ts, Duplicate: dup}
}

// extendTS unwraps the raw 32-bit RTP timestamp to 64 bits relative to the
// Stream's reference timestamp (ts64 and lastTS), handling the 32-bit wrap and
// small backward steps from reordered or duplicate packets. early reports a
// stamp from before the start of the timeline, for which ts64 is 0.
func (s *Stream) extendTS(ts uint32) (ts64 uint64, early bool) {
	d := ts - s.lastTS // uint32, wraps
	if d < 0x80000000 {
		return s.ts64 + uint64(d), false // forward, including 32-bit wrap
	}

	// Backward step. Negating a uint32 yields 2^32-d, which for
	// d >= 2^31 is exactly the backward magnitude. Clamp at zero: the
	// running value starts at the first packet's raw 32-bit timestamp,
	// so a stream that begins just after a timestamp wrap can see a
	// step reaching back further than everything accumulated so far,
	// and an unsigned subtraction would report that as an enormous
	// timestamp rather than one near the start of the stream.
	back := uint64(-d)
	if back > s.ts64 {
		return 0, true
	}
	return s.ts64 - back, false
}

// StreamStats is a snapshot of a Stream's cumulative counters.
type StreamStats struct {
	// Received is the number of headers observed.
	Received uint64
	// SeqGaps is the cumulative number of packets lost from the current SSRC. Like
	// ExtendedHighestSeq it is what an RTCP Receiver Report says about one source,
	// so an SSRC change starts it over; the other counters cover every source.
	SeqGaps uint64
	// Duplicates is the number of duplicate or reordered packets seen.
	Duplicates uint64
	// SSRCResets is the number of SSRC changes tolerated.
	SSRCResets uint64
	// ExtendedHighestSeq is (cycles << 16) | highest sequence number, the
	// extended highest sequence number an RTCP Receiver Report reports.
	ExtendedHighestSeq uint32
}

// Stats returns a snapshot of the Stream's counters.
func (s *Stream) Stats() StreamStats {
	return StreamStats{
		Received:           s.received,
		SeqGaps:            s.seqGaps,
		Duplicates:         s.duplicates,
		SSRCResets:         s.ssrcResets,
		ExtendedHighestSeq: uint32(s.cycles)<<16 | uint32(s.lastSeq),
	}
}
