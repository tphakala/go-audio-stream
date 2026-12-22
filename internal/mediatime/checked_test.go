package mediatime

import (
	"slices"
	"testing"
	"time"
)

func TestOffset(t *testing.T) {
	t.Parallel()
	var o Offset
	for i := range uint64(7) {
		if want := i * 1024 * 90000 / 44100; o.Ticks() != want {
			t.Errorf("frame %d starts at %d, want %d", i, o.Ticks(), want)
		}
		o.Add(1024, 90000, 44100)
	}

	o = Offset{}
	o.Add(1024, 90000, 0)
	if o.Ticks() != 1024 {
		t.Errorf("offset without a rate = %d, want 1024", o.Ticks())
	}
}

// packets is a run of packets, each stamped step ticks after the one before it and
// expected to begin with a gap of gap ticks.
type packets struct {
	n      int
	step   int64
	gap    uint64
	length frameLength // zero means the one of the test case
}

type frameLength struct{ samples, rate uint64 }

func TestCheckedGap(t *testing.T) {
	t.Parallel()
	// One packet for every frame of 1024 samples, 47 to the second.
	aac48 := frameLength{1024, 48000}
	short := frameLength{960, 48000}
	for _, tc := range []struct {
		name   string
		clock  uint64
		length frameLength
		units  uint64 // frames per packet, 0 means 1
		sent   []packets
	}{
		{"a hole counts after a second", 48000, aac48, 0, []packets{
			{n: 20, step: 1024},
			{n: 1, step: 1024 + 10240},
			{n: 60, step: 1024},
			{n: 1, step: 1024 + 10240, gap: 10240},
			{n: 60, step: 1024},
		}},
		{"an unreadable frame", 48000, aac48, 0, []packets{
			{n: 100, step: 1024},
			{n: 1, step: 1024, length: frameLength{0, 48000}},
			{n: 1, step: 1024, gap: 1024}, // nothing could be decoded from it
			{n: 10, step: 1024},
			{n: 1, step: 1024 + 10240, gap: 10240},
		}},
		{"the first packets share a stamp", 24000, frameLength{1024, 24000}, 0, []packets{
			{n: 3},
			{n: 40, step: 1024},
			{n: 1, step: 1024 + 2048, gap: 2048},
			{n: 40, step: 1024},
			{n: 1, step: 1024 + 4800, gap: 4800},
		}},
		{"stamps jitter by 15 ms", 48000, aac48, 0, append(
			slices.Repeat([]packets{{n: 1, step: 1024 - 1440}, {n: 1, step: 1024 + 1440}}, 40),
			packets{n: 1, step: 1024 + 48000, gap: 48000},
		)},

		{"frames twice as long", 48000, aac48, 0, []packets{{n: 200, step: 2048}}},
		{"frames twice as long, after a burst", 48000, aac48, 0, []packets{{n: 25}, {n: 200, step: 2048}}},
		{"1024 declared as 960, after a burst", 48000, short, 0, []packets{{n: 3}, {n: 200, step: 1024}}},
		{"frames half as long", 48000, frameLength{1024, 24000}, 0, []packets{
			{n: 200, step: 1024},
			{n: 1, step: 1024 + 96000}, // without this, too long a length reports nothing anyway
			{n: 200, step: 1024},
		}},

		{"every fourth packet is lost", 48000, aac48, 0, append(
			[]packets{{n: 60, step: 1024}},
			slices.Repeat([]packets{{n: 1, step: 2048, gap: 1024}, {n: 2, step: 1024}}, 30)...,
		)},
		{"frames become twice as long", 48000, aac48, 0, []packets{
			{n: 100, step: 1024},
			{n: 11, step: 2048, gap: 1024},
			{n: 200, step: 2048},
		}},
		{"frames become twice as long, three to a packet", 48000, aac48, 3, []packets{
			{n: 100, step: 3 * 1024},
			{n: 11, step: 3 * 2048, gap: 3 * 1024},
			{n: 200, step: 3 * 2048},
		}},
		// The second packet of a pair overlaps the first, and so seems to be in step.
		{"frames become twice as long, packets in pairs under one stamp", 48000, aac48, 0, slices.Concat(
			[]packets{{n: 101, step: 1024}, {n: 1}},
			slices.Repeat([]packets{{n: 1, step: 4096, gap: 2048}, {n: 1}}, 11),
			slices.Repeat([]packets{{n: 1, step: 4096}, {n: 1}}, 100),
		)},
		{"frames become twice as long, stamps 12.5 ms early and late", 48000, aac48, 0, slices.Concat(
			[]packets{{n: 100, step: 1024}, {n: 1, step: 1024 + 600, gap: 600}, {n: 1, step: 2048 - 1200}},
			slices.Repeat([]packets{{n: 1, step: 2048 + 1200, gap: 2048}, {n: 1, step: 2048 - 1200}}, 10),
			slices.Repeat([]packets{{n: 1, step: 2048 + 1200}, {n: 1, step: 2048 - 1200}}, 100),
		)},
		{"960 becomes 1024", 48000, short, 0, []packets{
			{n: 100, step: 960},
			{n: 11, step: 1024, gap: 64},
			{n: 200, step: 1024},
		}},
		{"a sample clock 200 ppm slow", 90000, frameLength{1024, 16000}, 0, append(
			[]packets{{n: 20, step: 5760}},
			slices.Repeat([]packets{{n: 5, step: 5761, gap: 1}, {n: 1, step: 5762, gap: 2}}, 500)...,
		)},

		{"every gap is 1/32 of a frame", 48000, aac48, 0, []packets{
			{n: 100, step: 1024},
			{n: 100, step: 1056, gap: 32},
		}},
		{"other samples", 48000, aac48, 0, []packets{
			{n: 100, step: 1024},
			{n: 1, step: 1024, length: short},
			{n: 1, step: 960 + 9600, length: short},
			{n: 60, step: 960, length: short},
			{n: 1, step: 960 + 9600, gap: 9600, length: short},
		}},
		{"another rate", 48000, aac48, 0, []packets{
			{n: 100, step: 1024},
			{n: 1, step: 1024, length: frameLength{1024, 24000}},
			{n: 1, step: 2048 + 9600, length: frameLength{1024, 24000}},
			{n: 60, step: 2048, length: frameLength{1024, 24000}},
			{n: 1, step: 2048 + 9600, gap: 9600, length: frameLength{1024, 24000}},
		}},
		{"the rate is unknown for a while", 48000, aac48, 0, []packets{
			{n: 100, step: 1024},
			{n: 1, step: 1024 + 9600, length: frameLength{1024, 0}},
			{n: 1, step: 1024},
			{n: 1, step: 1024 + 9600},
			{n: 60, step: 1024},
			{n: 1, step: 1024 + 9600, gap: 9600},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var c CheckedGap
			ts := uint64(1 << 33)
			for run, p := range tc.sent {
				length := p.length
				if length == (frameLength{}) {
					length = tc.length
				}
				for i := range p.n {
					ts += uint64(p.step)
					var at Offset
					for unit := range max(tc.units, 1) {
						want := time.Duration(0)
						if unit == 0 {
							want = PTSFromSamples(p.gap, int(tc.clock))
						}
						got := c.Next(ts, at.Ticks(), tc.clock, length.samples, length.rate)
						if got != want {
							t.Fatalf("run %d, packet %d, unit %d: gap = %v, want %v", run, i, unit, got, want)
						}
						at.Add(length.samples, tc.clock, length.rate)
					}
				}
			}
		})
	}
}

func TestCheckedGapRepeat(t *testing.T) {
	t.Parallel()
	const frame, clock = 1024, 48000

	t.Run("does not confirm a length", func(t *testing.T) {
		t.Parallel()
		// Frames twice as long as declared, each packet sent twice: counting the
		// repeats would make up for the difference.
		var c CheckedGap
		for i := range uint64(200) {
			if got := c.Next(i*2*frame, 0, clock, frame, clock); got != 0 {
				t.Fatalf("packet %d: gap = %v, want 0", i, got)
			}
			if i < 100 {
				c.Repeat(i*2*frame, clock, frame, clock)
			}
		}
	})
	t.Run("a run after a sequence restart is not missing", func(t *testing.T) {
		t.Parallel()
		var c CheckedGap
		for i := range uint64(100) {
			c.Next(i*frame, 0, clock, frame, clock)
		}
		for i := range uint64(100) {
			c.Repeat((100+i)*frame, clock, frame, clock)
		}
		if got := c.Next(200*frame, 0, clock, frame, clock); got != 0 {
			t.Errorf("gap = %v, want 0", got)
		}
		if got := c.Next(201*frame+clock, 0, clock, frame, clock); got != time.Second {
			t.Errorf("gap = %v, want 1s, so that the case above can fail", got)
		}
	})
}
