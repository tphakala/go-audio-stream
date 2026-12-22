package idle

import (
	"math"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 20 * time.Second
		var c Clock
		check := func(when string, want time.Duration) {
			t.Helper()
			if got := time.Until(c.Deadline(window)); got != want {
				t.Errorf("%s: deadline in %v, want %v", when, got, want)
			}
		}

		time.Sleep(time.Second)
		c.Start()
		check("at the start", window)
		time.Sleep(5 * time.Second)
		check("5 s into the wait", 15*time.Second)
		c.Waiting()
		check("after input", window)

		time.Sleep(5 * time.Second)
		c.Exclude(3 * time.Second)
		check("5 s into the wait, 3 s of them excluded", 18*time.Second)
		c.Exclude(time.Minute)
		check("after excluding more than the wait has lasted", window)

		c.Handling()
		time.Sleep(50 * time.Second)
		check("50 s into handling", window)
		c.Waiting()
		time.Sleep(25 * time.Second)
		check("25 s into the next wait", -5*time.Second)
	})
}

// A deadline without a monotonic reading would move with the wall clock.
func TestDeadlineIsMonotonic(t *testing.T) {
	var c Clock
	c.Start()
	waiting := c.Deadline(time.Second)
	c.Handling()
	handling := c.Deadline(time.Second)
	for _, d := range []time.Time{waiting, handling} {
		// time.Time exposes its monotonic reading only through String.
		if s := d.String(); !strings.Contains(s, " m=") {
			t.Errorf("deadline %q has no monotonic reading", s)
		}
	}
}

// A wait never counts from before a call of Waiting that has returned, also when
// other goroutines call it at the same time.
func TestOverlappingWaits(t *testing.T) {
	const window = time.Hour
	var c Clock
	c.Start()
	stop := make(chan struct{})
	var others sync.WaitGroup
	for range 2 * runtime.GOMAXPROCS(0) {
		others.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					c.Waiting()
				}
			}
		})
	}
	for start := time.Now(); time.Since(start) < 50*time.Millisecond && !t.Failed(); {
		before := time.Now()
		c.Waiting()
		if early := before.Add(window).Sub(c.Deadline(window)); early > 0 {
			t.Errorf("the wait counts from %v before the call", early)
		}
		if left := c.remaining(window); left > window {
			t.Errorf("%v left of a window of %v", left, window)
		}
	}
	close(stop)
	others.Wait()
}

// Edges a window can reach: the largest one, which callers use for "never", one
// that is partly over when the watchdog starts, and one so short that it passes
// between two instructions.
func TestEdgeWindows(t *testing.T) {
	t.Run("largest", func(t *testing.T) {
		var c Clock
		c.Start()
		time.Sleep(time.Millisecond)
		c.Waiting()
		if d := c.Deadline(math.MaxInt64); time.Until(d) <= 0 {
			t.Errorf("deadline %v is in the past", d)
		}
	})
	t.Run("partly over", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const window = 20 * time.Second
			var c Clock
			c.Start()
			start := time.Now()
			time.Sleep(15 * time.Second)
			if !c.Expired(window, nil) {
				t.Error("Expired = false, want true")
			}
			if got := time.Since(start); got != window {
				t.Errorf("the wait expired after %v, want %v", got, window)
			}
		})
	})
	t.Run("shortest while handling", func(t *testing.T) {
		var c Clock
		c.Start()
		c.Handling()
		stop := make(chan struct{})
		time.AfterFunc(10*time.Millisecond, func() { close(stop) })
		if c.Expired(1, stop) {
			t.Error("a wait expired while none was running")
		}
	})
}
