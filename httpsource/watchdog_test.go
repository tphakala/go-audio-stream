package httpsource

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
)

func TestWatchdogFiresOnIdle(t *testing.T) {
	header := stdWAVHeader(wavFormatPCM, 1, 8000, 16, wavUnbounded, wavUnbounded)
	// Send the header plus one frame, then park: no further data arrives, so
	// the read-idle watchdog must fire.
	release := make(chan struct{})
	defer close(release)
	body := slices.Concat(header, pcmMono(80))
	srv := httptest.NewServer(serveThenPark("audio/wav", body, release))
	defer srv.Close()

	c := openOK(t, srv, Config{ReadIdle: 50 * time.Millisecond})
	if err := waitResult(t, c, 5*time.Second); !errors.Is(err, audiostream.ErrReadTimeout) {
		t.Fatalf("Wait = %v, want ErrReadTimeout", err)
	}
}

func TestWatchdogNotTrippedBySteadyDrips(t *testing.T) {
	header := stdWAVHeader(wavFormatPCM, 1, 8000, 16, wavUnbounded, wavUnbounded)
	frame := pcmMono(40)
	// Drip a frame every 30ms for a while, comfortably under the 250ms window,
	// then end cleanly. The watchdog must never fire; Wait ends with ErrStreamEnded.
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(header)
		flush(w)
		for range 6 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			flush(w)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()

	c := openOK(t, srv, Config{ReadIdle: 250 * time.Millisecond})
	if err := waitResult(t, c, 10*time.Second); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded (watchdog should not fire)", err)
	}
}

func TestReadIdleDisabledByDefault(t *testing.T) {
	// With ReadIdle zero the watchdog never arms; a parked stream stays open
	// until Close. This mainly guards against a zero window arming a 0ns timer.
	header := stdWAVHeader(wavFormatPCM, 1, 8000, 16, wavUnbounded, wavUnbounded)
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(serveThenPark("audio/wav", header, release))
	defer srv.Close()

	c := openOK(t, srv, Config{})
	got := make(chan error, 1)
	go func() { got <- c.Wait(t.Context()) }()
	select {
	case err := <-got:
		t.Fatalf("Wait returned %v while the stream was parked and never closed", err)
	case <-time.After(200 * time.Millisecond):
	}
	_ = c.Close()
	if err := <-got; !errors.Is(err, audiostream.ErrClosed) {
		t.Fatalf("Wait = %v, want ErrClosed", err)
	}
}

// startPiped runs a Client on the body end of a pipe, so that a test inside a
// synctest bubble decides when the peer sends. A write returns once the client
// has read it. framer is nil for a PCM body.
func startPiped(readIdle time.Duration, framer compressedFramer, onFrame func(audiostream.Frame)) (c *Client, peer *io.PipeWriter) {
	body, peer := io.Pipe()
	c = &Client{
		cfg:  Config{ReadIdle: readIdle, OnFrame: onFrame},
		rate: 8000, channels: 1, frameBytes: 2, framer: framer,
		body: body, br: bufio.NewReader(body),
		cancel:  func() { _ = body.Close() },
		closing: make(chan struct{}),
		done:    make(chan struct{}),
	}
	c.idle.Start()
	c.wg.Add(1)
	go c.watchdog()
	go c.reader()
	return c, peer
}

// wantIdleTimeout waits for the watchdog to end c and checks that it did so
// exactly readIdle after since. The wait is bounded, because a watchdog that never
// fires would keep fake time running.
func wantIdleTimeout(t *testing.T, c *Client, readIdle time.Duration, since time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*readIdle)
	defer cancel()
	if err := c.Wait(ctx); !errors.Is(err, audiostream.ErrReadTimeout) {
		t.Errorf("Wait = %v, want ErrReadTimeout", err)
	}
	if got := time.Since(since); got != readIdle {
		t.Errorf("stream ended after %v of silence, want %v", got, readIdle)
	}
}

// TestSlowCallbackIsNotIdle covers a callback that runs longer than ReadIdle:
// the time it takes is not silence from the peer, so the stream goes on, and the
// watchdog still ends it exactly ReadIdle after the peer really went quiet.
func TestSlowCallbackIsNotIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readIdle = 20 * time.Second
		frames := 0
		c, peer := startPiped(readIdle, nil, func(audiostream.Frame) {
			frames++
			if frames == 1 {
				time.Sleep(50 * time.Second)
			}
		})

		for range 2 {
			// The second write waits until the callback has returned.
			if _, err := peer.Write(pcmMono(80)); err != nil {
				t.Errorf("write: %v", err)
			}
		}
		wantIdleTimeout(t, c, readIdle, time.Now())
		if frames != 2 {
			t.Errorf("delivered %d frames, want 2", frames)
		}
	})
}

// TestGoexitInCallbackEndsStream covers a callback that ends the reader goroutine,
// as t.FailNow in a consumer's test does: Wait returns the cause at once and does
// not need the watchdog for it.
func TestGoexitInCallbackEndsStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, peer := startPiped(20*time.Second, nil, func(audiostream.Frame) { runtime.Goexit() })
		if _, err := peer.Write(pcmMono(80)); err != nil {
			t.Errorf("write: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := c.Wait(ctx); !errors.Is(err, audiostream.ErrCallbackExit) {
			t.Errorf("Wait = %v, want ErrCallbackExit", err)
		}
	})
}

// TestReadsRestartTheWait covers reads that deliver nothing: there is no callback
// and, in the compressed body, not even a whole frame. Every read still counts.
func TestReadsRestartTheWait(t *testing.T) {
	for _, tc := range []struct {
		name   string
		framer compressedFramer
	}{
		{"PCM", nil},
		{"compressed", &mp3Stream{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const readIdle = 20 * time.Second
				c, peer := startPiped(readIdle, tc.framer, nil)
				for range 3 {
					time.Sleep(15 * time.Second)
					if _, err := peer.Write(make([]byte, 160)); err != nil {
						t.Errorf("write: %v", err)
					}
				}
				wantIdleTimeout(t, c, readIdle, time.Now())
			})
		})
	}
}
