package mediatime

import (
	"math/rand/v2"
	"testing"
	"time"
)

// gapStream drives a Gap with 20 ms frames on a 48 kHz clock. now is where the
// sender's timeline stands and filled is where a consumer stands that plays every
// frame and inserts the reported gap before it.
type gapStream struct {
	g      Gap
	now    int64
	filled int64
}

const (
	gapClock = 48000
	gapFrame = 960
	gapStart = 1 << 33
	gapMilli = gapClock / 1000
)

// frame delivers one frame stamped offset ticks away from its true time and
// returns the reported gap in ticks.
func (s *gapStream) frame(offset int64) int64 {
	gap := int64(s.g.Next(uint64(gapStart+s.now+offset), gapClock, gapFrame, gapClock).Seconds()*gapClock + 0.5)
	s.filled += gap + gapFrame
	s.now += gapFrame
	return gap
}

// A consumer that plays every frame and fills every gap stays within the wobble of
// the timestamps of the sender's timeline, however long the stream runs and
// wherever media is missing.
func TestGapKeepsFilledTimelineAligned(t *testing.T) {
	t.Parallel()
	const hour = 180_000
	for _, tc := range []struct {
		name   string
		stamp  func(i int64, r *rand.Rand) int64
		wobble int64 // ticks
	}{
		{"exact stamps", func(int64, *rand.Rand) int64 { return 0 }, 0},
		{"wall clock jitter", func(_ int64, r *rand.Rand) int64 { return r.Int64N(20*gapMilli+1) - 10*gapMilli }, 10 * gapMilli},
		{"bursts of 2 s under nearly one stamp", func(i int64, _ *rand.Rand) int64 {
			return -(i%100)*gapFrame + i%2 - i%100/40 // off by a tick or two
		}, 3},
		{"bursts of 1 s, a bad stamp in one every minute", func(i int64, _ *rand.Rand) int64 {
			if i%3000 == 2995 {
				return -(i%50)*gapFrame - 2*gapClock
			}
			return -(i % 50) * gapFrame
		}, 0},
		{"a bad stamp every minute", func(i int64, _ *rand.Rand) int64 {
			if i%3000 == 110 {
				return -2 * gapClock
			}
			return 0
		}, 0},
		{"two different bad stamps every minute", func(i int64, _ *rand.Rand) int64 {
			switch i % 3000 {
			case 110:
				return -2 * gapClock
			case 111:
				return -600 * gapMilli
			}
			return 0
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(1, 2))
			var s gapStream
			s.frame(0)
			for i := int64(1); i < hour; i++ {
				// Only between bursts: inside one, the overlap hides a loss until
				// the next burst.
				if i%100 == 0 && r.IntN(10) == 0 {
					s.now += r.Int64N(3 * gapClock) // the sender lost this much
				}
				s.frame(tc.stamp(i, r))
				if off := s.filled - s.now; off < -tc.wobble || off > tc.wobble {
					t.Fatalf("frame %d: filled timeline is %d ticks off the sender's, want at most %d", i, off, tc.wobble)
				}
			}
		})
	}
}

// After the sender's clock steps back for good, here in two steps, measuring starts
// over: nothing is reported for the steps, and a real hole more than half a second
// later is reported in full.
func TestGapRestartsAfterStepBack(t *testing.T) {
	t.Parallel()
	var s gapStream
	for i := range 200 {
		switch i {
		case 40:
			s.now -= gapClock
		case 50:
			s.now -= 10 * gapClock
		case 80:
			s.now += 3 * gapClock
		}
		want := int64(0)
		if i == 80 {
			want = 3 * gapClock
		}
		if got := s.frame(0); got != want {
			t.Fatalf("frame %d: gap = %d ticks, want %d", i, got, want)
		}
	}
}

// Opus DTX sends a lone frame every 400 ms, so every good frame starts past the
// position. Early stamps scattered between them are not a run, however many
// there are, and must not restart measuring.
func TestGapScatteredEarlyStampsDoNotRestart(t *testing.T) {
	t.Parallel()
	var s gapStream
	s.frame(0)
	for i := range 300 {
		s.now += 380 * gapMilli
		if i%3 == 2 {
			s.frame(-2 * gapClock)
			continue
		}
		s.frame(0)
		if s.filled != s.now {
			t.Fatalf("frame %d: filled timeline is %d ticks off the sender's, want 0", i, s.filled-s.now)
		}
	}
}

// 1152 samples at 44100 Hz last 2351.02 ticks of a 90 kHz clock. A day of them,
// stamped by a sender that rounds, must not add up to a gap, and must not use up
// part of a real one either.
func TestGapFractionalTicks(t *testing.T) {
	t.Parallel()
	const day = 24 * 3600 * 44100 / 1152
	var g Gap
	stamp := func(i uint64) uint64 { return gapStart + (i*1152*90000+22050)/44100 }
	for i := range uint64(day) {
		if gap := g.Next(stamp(i), 90000, 1152, 44100); gap != 0 {
			t.Fatalf("frame %d: gap = %v, want 0", i, gap)
		}
	}
	got := g.Next(stamp(day)+90000, 90000, 1152, 44100)
	if got < time.Second-20*time.Microsecond || got > time.Second+20*time.Microsecond {
		t.Errorf("gap after a day = %v, want 1s to the tick", got)
	}

	// The same day from a sender whose sample clock is 50 ppm slow: 4.32 s really
	// are missing, a fraction of a tick at a time.
	g = Gap{}
	var total time.Duration
	for i := range uint64(day) {
		total += g.Next(stamp(i)+i*1152*90000/44100/20000, 90000, 1152, 44100)
	}
	if want := 4320 * time.Millisecond; (total - want).Abs() > 100*time.Millisecond {
		t.Errorf("gaps of a slow sample clock add up to %v, want about %v", total, want)
	}
}

func TestGapRepeat(t *testing.T) {
	t.Parallel()
	next := func(g *Gap, ts uint64) time.Duration { return g.Next(ts, gapClock, gapFrame, gapClock) }

	t.Run("an old packet does not move the position", func(t *testing.T) {
		var g Gap
		next(&g, 0)
		next(&g, gapFrame)
		g.Repeat(0, gapClock, gapFrame, gapClock) // an old packet, delivered late
		if got := next(&g, 2*gapFrame+gapClock); got != time.Second {
			t.Errorf("gap = %v, want 1s", got)
		}
	})
	t.Run("measuring can start on one", func(t *testing.T) {
		var g Gap // the first packet carried a payload that was rejected
		g.Repeat(0, gapClock, gapFrame, gapClock)
		if got := next(&g, gapFrame+gapClock); got != time.Second {
			t.Errorf("gap = %v, want 1s", got)
		}
	})
	t.Run("a run after a sequence restart is not missing", func(t *testing.T) {
		var g Gap
		next(&g, 0)
		for i := range uint64(500) {
			g.Repeat((i+1)*gapFrame, gapClock, gapFrame, gapClock)
		}
		if got := next(&g, 501*gapFrame); got != 0 {
			t.Errorf("gap = %v, want 0", got)
		}
	})
}

// A track whose SDP names no usable clock rate has rate 0.
func TestGapUnknownClock(t *testing.T) {
	t.Parallel()
	var g Gap
	g.Next(0, 0, gapFrame, 0)
	g.Repeat(0, 0, gapFrame, 0)
	if got := g.Next(gapClock, 0, gapFrame, 0); got != 0 {
		t.Errorf("gap = %v, want 0", got)
	}
}
