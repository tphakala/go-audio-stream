package rtp

import "math"

// Stream maintains per-track RTP reception state: sequence continuity
// with wraparound, 64-bit timestamp unwrap that normally goes on when the
// sender's clock steps back, and SSRC-change detection.
// It is not safe for concurrent use; the RTSP client drives it from its
// single reader goroutine. The zero value is ready to use.
type Stream struct {
	// ClockRate is the RTP clock in Hz. It tells a clock that stepped back from
	// jitter. When it is 0, the clock is unknown and timestamps are only unwrapped.
	ClockRate int

	init    bool
	ssrc    uint32
	lastSeq uint16
	cycles  uint16
	// mayRestart is true when the last packet may have been the first one after a
	// restart, and restartSeq is the number that confirms it. See Observe.
	mayRestart bool
	restartSeq uint16

	// last is the stamp of the last packet that was not late. jumped is true after a
	// jump, until later stamps show whether the sender meant it, and since is then the
	// position that the last jump led to. left is an earlier stamp that the next one is
	// measured from as well. See place.
	last, left stamp
	jumped     bool
	since      int64
	// spacing is the last distance forward between two packets that was not a jump,
	// in ticks.
	spacing int64

	received   uint64
	seqGaps    uint64
	duplicates uint64
	ssrcResets uint64
}

// stamp is a raw RTP timestamp and its position on the 64-bit timeline.
type stamp struct {
	ts  uint32
	pos int64
}

// to returns the signed distance in ticks from a to ts, which is right within half
// the 32-bit range.
func (a stamp) to(ts uint32) int64 { return int64(int32(ts - a.ts)) }

// maxMisorder is how many packets behind the highest sequence number a packet can be
// and still count as late, as in RFC 3550 appendix A.1. Two in a row further behind
// mean that the sender restarted its count.
const maxMisorder = 100

// Update reports what one observed packet implies for a Stream.
type Update struct {
	// Gap is the number of packets lost immediately before this packet:
	// 0 for the first packet, an in-order successor, or a duplicate or
	// reordered packet; N when N sequence numbers were skipped.
	Gap uint64
	// Timestamp is the packet's position on a 64-bit timeline that starts at the
	// first packet's raw timestamp. The timeline normally goes on when the sender's
	// clock steps back, so from then on it differs from the raw timestamps. It is never
	// below 0: a position before that is reported as 0.
	Timestamp uint64
	// SSRCReset is true when this packet began a new SSRC and the Stream
	// reset its sequence and timestamp state.
	SSRCReset bool
	// Duplicate is true when the sequence number did not advance (a
	// duplicate, an old reordered packet, or the first packet of a restart).
	// The caller may still use the packet; over in-order TCP transport this is
	// rare.
	Duplicate bool
	// Restart is true for the two packets by which a sender shows that it started
	// its sequence numbers over without a new SSRC. The first one also has
	// Duplicate, because a single old packet looks the same. With the second one the
	// count goes on from the new numbers, and Gap is 0. A unit that began before the
	// restart does not continue in them.
	Restart bool
	// ClockStep is true when this packet's stamp is so far behind that the sender's
	// clock has probably stepped back. One bad stamp looks the same, and so does a
	// packet that is late by as much. An earlier pair of RTP and wall-clock time does
	// not hold for the new clock.
	ClockStep bool
}

// Observe folds one parsed header into the Stream and reports the loss,
// timing, restart, and SSRC implications. It updates the Stream's cumulative
// counters.
func (s *Stream) Observe(h Header) Update {
	s.received++

	if !s.init {
		s.init = true
		s.ssrc = h.SSRC
		s.lastSeq = h.SequenceNumber
		return Update{Timestamp: s.start(h.Timestamp)}
	}

	restart := s.mayRestart && h.SequenceNumber == s.restartSeq
	s.mayRestart = false

	if h.SSRC != s.ssrc {
		s.ssrc = h.SSRC
		s.lastSeq = h.SequenceNumber
		s.cycles = 0
		s.seqGaps = 0
		s.ssrcResets++
		return Update{Timestamp: s.start(h.Timestamp), SSRCReset: true}
	}

	d := h.SequenceNumber - s.lastSeq // uint16, wraps
	var gap uint64
	dup := false
	switch {
	case restart:
		// The second of two packets in a row with new numbers, as in RFC 3550
		// appendix A.1, except that any other packet in between ends the wait and
		// that a jump forward of any size counts as loss. Tested first, because this
		// packet can be close enough behind to look late.
		s.lastSeq, s.cycles, s.seqGaps = h.SequenceNumber, 0, 0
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
		// d >= 0x8000: a backward step, an old or reordered packet or the
		// first one of a restart. It does not advance the sequence view and is
		// never counted as tens of thousands of lost packets.
		dup = true
	}

	s.seqGaps += gap
	if dup {
		s.duplicates++
	}
	late := dup && s.lastSeq-h.SequenceNumber <= maxMisorder // uint16, wraps
	if dup && !late {
		restart, s.mayRestart, s.restartSeq = true, true, h.SequenceNumber+1
	}
	ts, step := s.place(h.Timestamp, late)
	return Update{Gap: gap, Timestamp: ts, Duplicate: dup, Restart: restart, ClockStep: step}
}

// start begins a new timeline at the raw timestamp ts and returns its position.
func (s *Stream) start(ts uint32) uint64 {
	s.last = stamp{ts, int64(ts)}
	s.left, s.jumped, s.spacing = s.last, false, 0
	return uint64(ts)
}

// place returns the position of the timestamp ts on the timeline and whether ts is far
// enough behind for a step back, and moves the timeline there unless the packet is late.
//
// A stamp far behind the last one has two possible reasons: the sender's clock
// stepped back for good, or this one stamp is bad. Only later packets show which,
// but this one is delivered now. So it is placed after the last one by the distance in
// spacing, which is at most half a second, and left holds an earlier stamp to measure
// from when this one turns out to be bad. The next stamp then decides:
//
//   - It is close to this one: the clock did step back. It is placed by its distance
//     from this one, so the timeline goes on with the sender's own spacing.
//   - It is close to left: this one was bad. It is placed by its distance from left,
//     as if the bad stamp had never been there.
//
// A stamp far ahead is normal after a silence or a loss and is placed by its
// distance. It can be bad as well, so left is remembered in the same way. It is
// forgotten once a stamp is more than half a second past the position that the jump
// led to, because by then the sender keeps to its new clock.
//
// Far means more than half a second. Anything less can be jitter, and following it
// back is right. A late packet belongs to a time already passed, so it is placed by
// its distance and does not move the timeline. One that is far behind still counts as a
// step back, because the sequence numbers can have started over at most maxMisorder back.
//
// Some input can be read in two ways, and these limits follow from the choice:
//
//   - Several bad stamps in a row can count as a new clock. The timeline can then stay
//     ahead when the sender returns.
//   - A step back into the range that the last packet's own jump forward skipped
//     looks like decode order or the end of a bad stamp. The timeline goes back.
//   - An unusual decode order of video can look like a step back, such as 0 3 4 1 2
//     with pictures more than half a second apart. The timeline can then stay ahead
//     for good.
//   - A step back of more than half the 32-bit range looks like a jump forward.
//   - A small step back can be taken for one bad stamp followed by an early one, the
//     more so the further apart the packets are. The timeline goes back.
//   - Soon after a step back, a silence, a loss or a bad stamp can look like the end of
//     a bad stamp. The timeline can then go back, or stay off for good.
//   - A late packet from before a step back is placed ahead by the whole step when the
//     clock before the step is forgotten, or when its stamp is more than half a second
//     before the last one of that clock. The timeline does not move.
//   - A packet more than maxMisorder behind that is late after all moves the
//     timeline. The next packet in order normally returns it.
//   - When the sequence numbers start over at most maxMisorder back, the packets look
//     late until the numbers have passed the old highest one. Until then their
//     positions follow the raw timestamps.
func (s *Stream) place(ts uint32, late bool) (at uint64, step bool) {
	limit := int64(s.ClockRate) / 2
	if s.ClockRate <= 0 {
		limit = math.MaxInt32 + 1 // the clock is unknown, so no distance is a jump
	}
	// prev is the stamp that ts is measured from, and d the distance.
	prev, d := s.last, s.last.to(ts)
	jumped := s.jumped
	if e := s.left.to(ts); s.returns(d, e, limit) {
		prev, d, jumped = s.left, e, false
	}
	pos := prev.pos + d
	step = d < -limit
	if late {
		return uint64(max(pos, 0)), step
	}
	if step {
		pos = prev.pos + s.spacing
	} else if jumped && pos-s.since > limit {
		jumped = false // the sender keeps to its new clock
	}
	if step || d > limit {
		// A second jump right after the first one means that the first stamp was
		// probably bad too. The sender does not return to a bad stamp, so left stays.
		if !jumped || prev.pos > s.since {
			s.left = prev
		}
		jumped, s.since = true, pos
	} else if !jumped && d != 0 {
		s.left = prev
	}
	if d > 0 && d <= limit {
		s.spacing = d
	}
	s.last, s.jumped = stamp{ts, pos}, jumped
	return uint64(max(pos, 0)), step
}

// returns reports whether a stamp is to be measured from left instead of last. d and
// e are its distances from last and from left.
func (s *Stream) returns(d, e, limit int64) bool {
	// While the last stamp is not past the jump, little speaks for it, so left is as
	// likely to be right as last.
	alone := s.jumped && s.last.pos <= s.since
	switch {
	case e < -limit:
		// Far behind left as well, so it is a step from there too.
		return false
	case d < -limit:
		// Far behind last. Close to left, it is back from a jump forward. Without a
		// jump, left is simply the stamp before last: when last was a little too far
		// ahead and this one is a little behind, that must not look like a step.
		// Between the two, it is in what a lone jump forward skipped: video in decode
		// order sends a later picture first and the ones before it next.
		return e <= limit || alone
	case d > limit:
		// Far ahead of last. Close to left, it is back from a bad stamp behind it.
		// Far ahead of both, media was lost, and after a lone jump back the nearer
		// one is measured from: a bad stamp has then ended in a loss.
		return e <= limit || alone && e < d
	default:
		// Close to last. When it is also close to left, the lone jump was a bad stamp
		// only just out of reach.
		return e <= limit && alone
	}
}

// StreamStats is a snapshot of a Stream's cumulative counters.
type StreamStats struct {
	// Received is the number of headers observed.
	Received uint64
	// SeqGaps is the cumulative number of packets lost from the current SSRC. Like
	// ExtendedHighestSeq it is what an RTCP Receiver Report says about one source,
	// so an SSRC change or a restart of the sequence numbers starts both over; the
	// other counters cover everything received.
	SeqGaps uint64
	// Duplicates is the number of duplicate or reordered packets seen, and of
	// packets that began a restart of the sequence numbers.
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
