package mediatime

import (
	"testing"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
)

func TestSameClock(t *testing.T) {
	t.Parallel()
	const (
		rate  = 8000
		stamp = 5000
	)
	at := time.Now()
	valid := audiostream.SenderClock{RTPTime: stamp, NTPTime: time.Unix(1_000_000_000, 0), ReceivedAt: at, ClockRate: rate, Valid: true}
	for _, tc := range []struct {
		name string
		sc   *audiostream.SenderClock
		off  time.Duration // media time minus local time, two seconds after the report
		want bool
	}{
		{"on time", &valid, 0, true},
		{"a little behind", &valid, -400 * time.Millisecond, true},
		{"a little ahead", &valid, 400 * time.Millisecond, true},
		{"stepped back", &valid, -600 * time.Millisecond, false},
		{"stepped forward", &valid, 600 * time.Millisecond, false},
		{"nil", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const age = 2 * time.Second
			ts := stamp + uint32((age+tc.off)*rate/time.Second)
			if got := SameClock(tc.sc, ts, at.Add(age)); got != tc.want {
				t.Errorf("SameClock = %v, want %v", got, tc.want)
			}
		})
	}
}

// Without a usable pair both distances can be 0 at the time of the report.
func TestSameClockUnusable(t *testing.T) {
	t.Parallel()
	at := time.Now()
	for _, sc := range []audiostream.SenderClock{
		{ReceivedAt: at, ClockRate: 8000},
		{ReceivedAt: at, Valid: true},
	} {
		if SameClock(&sc, 0, at) {
			t.Errorf("SameClock = true for %+v", sc)
		}
	}
}
