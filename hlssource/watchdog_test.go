package hlssource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
)

const (
	memHost     = "http://hls.test"
	memPlaylist = "/media.m3u8"
	memReadIdle = 20 * time.Second
)

// memServer returns the origin startMem's playlist points into: the
// initialization segment and the fragment of its one segment.
func memServer() *hlsServer {
	return &hlsServer{segments: map[string][]byte{
		initURL2: buildInitSegment(altASC, 44100, trackInit2),
		fragURL1: buildFragment(trackInit2, fmp4Samples(2, 40), 1024),
	}}
}

// startMem runs a Client against handler over an in-memory network, so that a
// synctest bubble's fake time advances. It is where Open leaves off: one frame of
// the first segment is pending, and the playlist has one more segment, whose new
// initialization segment changes the configuration. After it, a live playlist is
// reloaded from memPlaylist and a VOD ends.
func startMem(t *testing.T, handler http.Handler, live bool, onFrame func(audiostream.Frame), onCodecUpdate func(audiostream.CodecUpdate)) *Client {
	t.Helper()
	demux, err := newFMP4Demux(buildInitSegment(wantASC, 44100, trackInit1))
	if err != nil {
		t.Fatalf("newFMP4Demux: %v", err)
	}
	c := newMemClient(t, handler, &Config{ReadIdle: memReadIdle, OnFrame: onFrame, OnCodecUpdate: onCodecUpdate}, demux,
		&mediaPlaylist{endList: !live, targetDuration: 10 * time.Second, segments: []mediaSegment{
			{seq: 1, uri: memHost + fragURL1, initURI: memHost + initURL2},
		}})
	c.initURI = memHost + initURL
	c.asc = wantASC
	c.pending = []pendingAU{{data: []byte{1}}}
	c.idle.Start()
	c.wg.Add(1)
	go c.watchdog()
	go c.reader()
	return c
}

// newMemClient returns a Client that is ready to read media from handler over an
// in-memory network and reloads it from memPlaylist. No goroutine runs yet.
func newMemClient(t *testing.T, handler http.Handler, cfg *Config, demux segmentDemuxer, media *mediaPlaylist) *Client {
	t.Helper()
	// Requests get far longer than ReadIdle, so only the watchdog can give up on one.
	cfg.Timeout = time.Hour
	cfg.applyDefaults()
	ctx, cancel := context.WithCancel(t.Context())
	return &Client{
		cfg:      *cfg,
		httpc:    httptest.NewTestServer(t, handler).Client(),
		baseCtx:  ctx,
		cancel:   cancel,
		demux:    demux,
		media:    media,
		mediaURL: mustURL(t, memHost+memPlaylist),
		closing:  make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// TestSlowCallbackIsNotIdle covers callbacks that run longer than ReadIdle: the
// time they take is not silence from the peer, so a VOD still plays to its end.
func TestSlowCallbackIsNotIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slow = 50 * time.Second
		frames, updates := 0, 0
		c := startMem(t, memServer(), false,
			func(audiostream.Frame) {
				frames++
				if frames == 1 {
					time.Sleep(slow)
				}
			},
			func(audiostream.CodecUpdate) {
				updates++
				time.Sleep(slow)
			})

		if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
			t.Errorf("Wait = %v, want ErrStreamEnded", err)
		}
		if frames != 3 || updates != 1 {
			t.Errorf("got %d frames and %d codec updates, want 3 and 1", frames, updates)
		}
	})
}

// TestGoexitInCallbackEndsStream covers a callback that ends the reader goroutine,
// as t.FailNow in a consumer's test does: Wait returns the cause at once and does
// not need the watchdog for it.
func TestGoexitInCallbackEndsStream(t *testing.T) {
	for _, tc := range []struct {
		name          string
		onFrame       func(audiostream.Frame)
		onCodecUpdate func(audiostream.CodecUpdate)
	}{
		{"OnFrame", func(audiostream.Frame) { runtime.Goexit() }, func(audiostream.CodecUpdate) {}},
		{"OnCodecUpdate", nil, func(audiostream.CodecUpdate) { runtime.Goexit() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := startMem(t, memServer(), false, tc.onFrame, tc.onCodecUpdate)
				ctx, cancel := context.WithTimeout(t.Context(), 10*memReadIdle)
				defer cancel()
				if err := c.Wait(ctx); !errors.Is(err, audiostream.ErrCallbackExit) {
					t.Errorf("Wait = %v, want ErrCallbackExit", err)
				}
			})
		})
	}
}

// silentAfter serves origin until path has been answered n times, then leaves
// requests for it unanswered. It calls mark whenever it has answered one.
func silentAfter(origin *hlsServer, path string, n int, mark func()) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path && origin.requestCount(path) == n {
			<-r.Context().Done()
			return
		}
		origin.ServeHTTP(w, r)
		mark()
	}
}

// signOfLife records when a source last had something from its peer or returned
// from a callback.
type signOfLife struct{ at atomic.Pointer[time.Time] }

func (s *signOfLife) mark() { now := time.Now(); s.at.Store(&now) }

// wantIdleTimeout waits for the watchdog to end c and checks that it did so
// exactly ReadIdle after the last sign of life. The wait is bounded, because a
// watchdog that never fires would keep fake time running.
func (s *signOfLife) wantIdleTimeout(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	if err := c.Wait(ctx); !errors.Is(err, audiostream.ErrReadTimeout) {
		t.Errorf("Wait = %v, want ErrReadTimeout", err)
	}
	if got := time.Since(*s.at.Load()); got != memReadIdle {
		t.Errorf("source ended after %v of silence, want %v", got, memReadIdle)
	}
}

// TestSilentServerIsIdle covers a server that stops answering after a slow
// callback: the wait runs again once the callback has returned.
func TestSilentServerIsIdle(t *testing.T) {
	const slow = 50 * time.Second
	for _, tc := range []struct{ name, silent string }{
		{"after OnCodecUpdate", fragURL1},
		{"after OnFrame", memPlaylist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var last signOfLife
				c := startMem(t, silentAfter(memServer(), tc.silent, 0, last.mark), true,
					func(audiostream.Frame) { time.Sleep(slow); last.mark() },
					func(audiostream.CodecUpdate) { time.Sleep(slow); last.mark() })
				last.wantIdleTimeout(t, c)
			})
		})
	}
}

// TestFetchesRestartTheWait covers a slow server and no callbacks, so that only
// the fetches can restart the wait. Each of them is needed: without the
// initialization segment, the segment or either request of a reload that brings
// nothing new, the others are too far apart for ReadIdle. A reload makes two,
// because this server answers it with a master playlist.
func TestFetchesRestartTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const variant = "/audio.m3u8"
		origin := memServer()
		// The same configuration as before, which is no codec change.
		origin.segments[initURL2] = buildInitSegment(wantASC, 44100, trackInit2)
		origin.segments[variant] = []byte(buildMediaPlaylist(10, 1, false, []segSpec{{uri: fragRel1, duration: 10}}))
		origin.playlist = func(int) (string, int) {
			return "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000\naudio.m3u8\n", http.StatusOK
		}
		var last signOfLife
		serve := silentAfter(origin, variant, 2, last.mark)
		c := startMem(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case memPlaylist, variant:
				time.Sleep(6 * time.Second) // on top of the wait between reloads
			default:
				time.Sleep(15 * time.Second)
			}
			serve(w, r)
		}), true, nil, nil)
		last.wantIdleTimeout(t, c)
	})
}
