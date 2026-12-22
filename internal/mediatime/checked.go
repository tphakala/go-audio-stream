package mediatime

import "time"

const (
	// precision is how closely the timestamps have to follow the frame length: to
	// 1/32 of a second over a stretch of one second. Twice that is still less than
	// the 67 ms a second by which the closest wrong AAC length is off, 960 samples
	// for 1024. The check cannot see a smaller error, so a gap below 1/32 of a
	// frame says nothing against the length either.
	precision = 32
	// maxGapRun is how many packets in a row may begin with a gap before the length
	// is no longer trusted. A sender that drops one packet in five rarely gets there.
	maxGapRun = 8
)

// Offset is where the next frame of a packet starts, in RTP ticks after the
// packet's timestamp. It counts exactly as Gap does, so that the frames of one
// packet never seem to have a gap between them. The zero value is the first frame.
type Offset struct{ pos Gap }

// Ticks returns the offset in whole ticks.
func (o *Offset) Ticks() uint64 { return o.pos.end }

// Add moves past one frame. With rate 0 the samples count as ticks, which is right
// for a sender that stamps in samples.
func (o *Offset) Add(samples, clock, rate uint64) {
	if rate == 0 {
		clock, rate = 1, 1
	}
	o.pos.add(samples*clock, rate)
}

// CheckedGap is a Gap for a stream whose declared frame length may be wrong. It
// reports nothing until the timestamps have moved in step with the length for one
// second, because a length that is too short would report a gap before every frame.
//
// Comparing the declared rate with the RTP clock does not find such a stream.
// FFmpeg, copying HE-AAC as MP4A-LATM, declares both as 48000 while a frame
// lasts 2048 ticks, not 1024. MediaMTX drops the SBR extension from the config,
// and then both say 24000.
//
// The timestamps may neither run ahead of the media nor fall behind it. Without
// the second bound, a burst of packets under one stamp makes up for a length that
// is too short, and confirms it.
//
// Do not use it for Opus: with DTX a stream may never have one second without a
// gap.
//
// The zero value is ready to use. It is not safe for concurrent use.
type CheckedGap struct {
	gap              Gap
	samples, rate    uint64 // the length being checked
	begun, confirmed bool
	start            uint64 // timestamp the current stretch began at
	media            Offset // media since then
	gapRun           int    // packets in a row that began with a gap
}

// Next is like Gap.Next for a frame that starts offset ticks into a packet stamped
// ts, but returns 0 while the length is not confirmed. A new length has to be
// confirmed again. So does one with which 8 packets in a row begin with a gap,
// since a relay can change to another source under the same SSRC.
//
// samples is 0 for a frame too damaged to tell its length. It says nothing about
// the length of the others, and its span counts as missing before the next one.
func (c *CheckedGap) Next(ts, offset, clock, samples, rate uint64) time.Duration {
	if samples == 0 {
		return 0
	}
	if samples != c.samples || rate != c.rate {
		*c = CheckedGap{samples: samples, rate: rate}
	}
	if clock == 0 || rate == 0 {
		return 0
	}
	if !c.confirmed {
		if offset == 0 {
			c.check(ts, clock)
		}
		c.media.Add(samples, clock, rate)
	}
	missing := c.gap.Next(ts+offset, clock, samples, rate)
	switch {
	case !c.confirmed:
		return 0
	case offset > 0:
		// Not the start of a packet, so it says nothing about the run.
	case missing < PTSFromSamples(samples, int(rate))/precision:
		// Also a sample clock that runs slow, where every packet is a tick late.
		c.gapRun = 0
	default:
		c.gapRun++
		if c.gapRun == maxGapRun {
			*c = CheckedGap{samples: samples, rate: rate}
			return 0
		}
	}
	return missing
}

// Repeat is like Gap.Repeat. A repeated frame never counts towards confirming the
// length, as its media was counted before.
func (c *CheckedGap) Repeat(ts, clock, samples, rate uint64) {
	if samples == c.samples && rate == c.rate {
		c.gap.Repeat(ts, clock, samples, rate)
	}
}

// check confirms the length once a stretch of one second is complete, or begins a
// new one at ts. That also restarts gap: it may be ahead of the stream after
// packets that shared a stamp, and would hide part of the next real gap.
func (c *CheckedGap) check(ts, clock uint64) {
	media, tolerance := c.media.Ticks(), clock/precision
	if !c.begun || ts < c.start || ts-c.start > media+tolerance || ts-c.start+tolerance < media {
		*c = CheckedGap{samples: c.samples, rate: c.rate, begun: true, start: ts}
		return
	}
	c.confirmed = media >= clock
}
