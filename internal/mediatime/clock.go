package mediatime

import (
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
)

// SameClock reports whether the RTP timestamp ts of a packet received at now is on the
// clock that the Sender Report behind sc described: since the report, as much media
// time must have passed as local time, to within half a second. After a step back a
// report of the new clock can already be there, because reports and media take
// different ways. The timestamps alone cannot tell, since a small step leaves the old
// ones close to the new ones. sc may be nil, which fits nothing.
func SameClock(sc *audiostream.SenderClock, ts uint32, now time.Time) bool {
	if sc == nil {
		return false
	}
	media := sc.WallClock(ts).Sub(sc.NTPTime)
	return (media - now.Sub(sc.ReceivedAt)).Abs() <= time.Second/2
}
