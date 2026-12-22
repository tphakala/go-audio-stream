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
	"sync"
	"time"
)

// Clock records when the current wait for the peer began. Call Start before the
// first use. Every method is safe from any goroutine.
//
// Waiting and remaining read the time while they hold the lock. So of two
// overlapping calls of Waiting the later reading stays, and a wait is never
// measured from the start of the one before it, however long the scheduler pauses
// a goroutine.
type Clock struct {
	mu       sync.Mutex
	since    time.Time // when the current wait began
	handling bool      // the source is not waiting for the peer
}

// Start sets the clock going with a wait that begins now.
func (c *Clock) Start() { c.Waiting() }

// Waiting starts the wait over: the source waits for the peer from now on. Call
// it when the peer has shown a sign of life and when a callback has returned.
func (c *Clock) Waiting() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.since, c.handling = time.Now(), false
}

// Handling suspends the wait until the next call of Waiting.
func (c *Clock) Handling() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handling = true
}

// Exclude leaves the last d out of the current wait: the source spent that time on
// something other than waiting, and the peer showed no sign of life that would
// start the wait over. d must not be negative.
func (c *Clock) Exclude(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A wait that started over meanwhile is shorter than d, and none of it counts.
	if now := time.Now(); now.Sub(c.since) > d {
		c.since = c.since.Add(d)
	} else {
		c.since = now
	}
}

// Deadline returns when the wait will have lasted window, which must be positive.
// It carries a monotonic reading. While the source is handling input there is no
// wait to bound, so it is a full window from now.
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
func (c *Clock) remaining(window time.Duration) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handling {
		return window
	}
	return window - time.Since(c.since)
}
