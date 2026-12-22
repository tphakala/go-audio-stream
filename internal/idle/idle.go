// Package idle holds the clock behind the read-idle watchdogs of the sources: it
// says since when a source has been waiting for its peer.
//
// Two rules make a watchdog built on it safe. Only the wait for the peer counts,
// never the time a source spends handling what the peer sent, so a slow OnFrame
// callback is not mistaken for a silent peer. And all arithmetic is monotonic, so
// a wall clock step (a board without an RTC getting its time from NTP after boot)
// neither ends a live session nor hides a dead one.
package idle

import (
	"sync/atomic"
	"time"
)

// handling is the since value while the source is not waiting for the peer.
const handling = -1

// Clock records when the current wait for the peer began. Call Start before the
// first use and before sharing the Clock. Every other method is safe from any
// goroutine, and only Expired allocates, one timer for each call.
type Clock struct {
	// origin keeps the monotonic reading a bare UnixNano would lose; since is the
	// time after origin, so an atomic can carry it.
	origin time.Time
	since  atomic.Int64
}

// Start sets the clock going with a wait that begins now.
func (c *Clock) Start() {
	c.origin = time.Now()
	c.since.Store(0)
}

// Waiting starts the wait over: the source waits for the peer from now on. Call
// it when the peer has shown a sign of life and when a callback has returned.
func (c *Clock) Waiting() { c.since.Store(int64(time.Since(c.origin))) }

// Handling suspends the wait until the next call of Waiting.
func (c *Clock) Handling() { c.since.Store(handling) }

// Deadline returns when the wait will have lasted window. It carries a monotonic
// reading. While the source is handling input there is no wait to bound, so it is
// a full window from now.
func (c *Clock) Deadline(window time.Duration) time.Time {
	// In this order a pause between the two clock readings can only make the
	// deadline late, never early.
	rem := c.remaining(window)
	return time.Now().Add(rem)
}

// Expired blocks until a wait has lasted window and reports true, or returns
// false once stop is closed. window must be positive. It is the watchdog of a
// source whose reads take no deadline: each time its timer fires it measures what
// is left of the current wait and sleeps for that, so a wait that started over
// meanwhile, or input still being handled, never counts as expired.
func (c *Clock) Expired(window time.Duration, stop <-chan struct{}) bool {
	timer := time.NewTimer(c.remaining(window))
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return false
		case <-timer.C:
			rem := c.remaining(window)
			if rem <= 0 {
				return true
			}
			timer.Reset(rem)
		}
	}
}

// remaining returns how much of window is left of the current wait, or all of it
// while the source is handling input. It subtracts the time already waited rather
// than adding window to a point in time, which would wrap for a window near the
// largest Duration.
//
// It measures again when since changed meanwhile. A goroutine that the scheduler
// pauses after loading since would otherwise measure a wait that has started over
// from the start of the previous one, and find it expired.
func (c *Clock) remaining(window time.Duration) time.Duration {
	for {
		since := c.since.Load()
		if since == handling {
			return window
		}
		rem := window - (time.Since(c.origin) - time.Duration(since))
		if c.since.Load() == since {
			return rem
		}
	}
}
