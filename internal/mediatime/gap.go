package mediatime

import "time"

// Gap measures the media missing between the frames of one RTP stream. It keeps
// the position just past all the media delivered so far, and a frame that starts
// beyond that position reports the distance as missing.
//
// Every frame moves the position forward by its whole duration, also a frame
// that starts before it. That is what bounds the error on a sender that stamps
// packets from a wall clock: a stamp up to half a second late is reported once
// and absorbs the later ones, where measuring from the end of the previous frame
// alone would report a false gap on every other frame, without limit. The price
// is that a real gap is reported short by whatever overlap preceded it.
//
// The clock and rate arguments are RTP clock rates that fit 32 bits and an int,
// and samples is the length of one frame, so the products below fit. This is not
// checked: beyond it a gap is wrong, though never negative.
//
// The zero value is ready to use. It is not safe for concurrent use.
type Gap struct {
	started bool
	// end is the position in RTP ticks. frac is the rest of it, in 1/rate of a
	// tick: 1152 samples at 44100 Hz are not a whole number of 90 kHz ticks, and
	// rounding them off would drift by tens of milliseconds per hour.
	end  uint64
	frac uint64
	rate uint64
	// stepped is true during a run of frames that start more than half a second
	// before end. steppedAt is the earliest start in that run, and steppedEnd is
	// where end was when it began, so end-steppedEnd is the media it holds.
	stepped    bool
	steppedAt  uint64
	steppedEnd uint64
}

// Next returns the media missing before a frame that starts at ts, an unwrapped
// timestamp on a clock of clock Hz, and holds samples sample frames at rate Hz.
// It is 0 for the first frame and when clock or rate is 0.
//
// Frames that start more than half a second before the position can mean that one
// stamp far ahead moved the position too far, that the sender's clock took a small
// step back (rtp.Stream takes the larger ones out of ts), or that its sample clock
// has run ahead of its RTP clock by that much. Measuring then has to restart from
// them. It does so once a run of such frames has advanced by more than half a second
// and holds more than half a second of media. The first half rules out a burst sent
// under one stamp, which holds media while its stamps stand still. The second rules
// out a few bad stamps, which can jump but hold little media. Restarting on either
// would move the position back and turn the return to normal into a false gap. A gap
// in the stream before the restart is not reported. Some bursts still restart
// measuring by mistake, such as one of several seconds whose stamps advance, but
// slower than its media.
//
// A backlog sent under one late stamp is reported as a gap, because when it
// arrives it looks exactly like one.
func (g *Gap) Next(ts, clock, samples, rate uint64) time.Duration {
	if clock == 0 || rate == 0 {
		return 0
	}
	limit := clock / 2
	var missing uint64
	switch {
	case !g.started:
		g.moveTo(ts)
	case ts > g.end:
		// Whole ticks only. The position moves by what is reported and keeps its
		// fraction, so what was rounded off counts towards the next gap.
		missing = ts - g.end
		if g.frac > 0 {
			missing--
		}
		g.end += missing
		g.stepped = false
	case g.end-ts <= limit:
		g.stepped = false
	case !g.stepped:
		g.stepped, g.steppedAt, g.steppedEnd = true, ts, g.end
	case ts < g.steppedAt:
		g.steppedAt = ts
	case ts-g.steppedAt > limit && g.end-g.steppedEnd > limit:
		g.moveTo(ts)
	}
	g.add(samples*clock, rate)
	return PTSFromSamples(missing, int(clock))
}

// Repeat takes note of a frame whose sequence number did not advance. A true
// duplicate lies before the position and leaves it alone. A sender that starts
// its sequence numbers over at most 100 back, without a new SSRC, makes every
// packet look like one until the count catches up; those frames are delivered, so
// they must not add up to a gap when it does.
func (g *Gap) Repeat(ts, clock, samples, rate uint64) {
	if clock == 0 || rate == 0 || ts+samples*clock/rate <= g.end {
		return
	}
	g.moveTo(ts)
	g.add(samples*clock, rate)
}

// moveTo puts the position at ts.
func (g *Gap) moveTo(ts uint64) { g.started, g.end, g.frac, g.stepped = true, ts, 0, false }

// add moves the position forward by n/rate ticks.
func (g *Gap) add(n, rate uint64) {
	if g.rate != rate {
		g.rate, g.frac = rate, 0
	}
	n += g.frac
	g.end += n / rate
	g.frac = n % rate
}
