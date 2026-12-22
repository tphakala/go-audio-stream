package rtsp_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/internal/testserver"
	"github.com/tphakala/go-audio-stream/rtsp"
	"github.com/tphakala/go-audio-stream/rtsp/rtp"
)

// The stall tests stream L16 mono at 48 kHz in 20 ms packets.
const (
	stallSDP = "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\n" +
		"s=stall\r\n" +
		"t=0 0\r\n" +
		"m=audio 0 RTP/AVP 96\r\n" +
		"a=rtpmap:96 L16/48000/1\r\n" +
		"a=control:trackID=1\r\n"
	stallSSRC       = 0xABCD
	stallFrameTicks = 960
	stallFrameTime  = 20 * time.Millisecond
	stallFrameBytes = 2 * stallFrameTicks
)

// stallPayload returns the i-th packet's L16 payload, different for every packet
// and at every offset, so a lost, repeated or shifted byte shows.
func stallPayload(i int) []byte {
	b := make([]byte, stallFrameBytes)
	for off := 0; off < len(b); off += 4 {
		binary.BigEndian.PutUint32(b[off:], uint32(i*stallFrameBytes+off))
	}
	return b
}

// stallFrame returns the bytes OnFrame must see for the i-th packet: its payload
// as s16le.
func stallFrame(i int) []byte {
	b := stallPayload(i)
	for off := 0; off < len(b); off += 2 {
		b[off], b[off+1] = b[off+1], b[off]
	}
	return b
}

// stallPacket returns the i-th packet as it goes on the wire, interleaved on
// channel 0 and stamped mediaTime after the first one.
func stallPacket(t *testing.T, i int, mediaTime time.Duration) []byte {
	t.Helper()
	ts := uint32(mediaTime / stallFrameTime * stallFrameTicks)
	raw, err := rtsp.MarshalInterleaved(0, buildRTPPacket(96, uint16(i), ts, stallSSRC, false, stallPayload(i)))
	if err != nil {
		t.Fatalf("marshal packet %d: %v", i, err)
	}
	return raw
}

// stallSession is a playing session over net.Pipe inside a synctest bubble. The
// server side of playInBubble reads all the time, because a pipe has no buffer and
// a keepalive would block the client otherwise. The fields the server goroutine
// writes may be read once served is closed.
type stallSession struct {
	client     *rtsp.Client
	server     *testserver.ServerConn
	start      time.Time // when Play returned, which is when PLAY was answered
	served     chan struct{}
	keepalives []time.Time
	reports    []time.Time // Receiver Reports
}

// stallDialToPlay is how long a session waits between the dial and Play, longer
// than the ReadIdle of TestStallPastReadIdle: a caller may take its time there,
// and only the wait after Play counts.
const stallDialToPlay = 9 * time.Second

// playInBubble starts a session whose server advertises a session timeout of
// timeout seconds and then serves the client until it leaves.
func playInBubble(t *testing.T, timeout int, cfg *rtsp.Config) *stallSession {
	t.Helper()
	return playThen(t, timeout, cfg, (*stallSession).serve)
}

// playThen starts a session like playInBubble whose server runs then once it has
// answered PLAY.
func playThen(t *testing.T, timeout int, cfg *rtsp.Config, then func(*stallSession)) *stallSession {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	// A failing test must not leave a goroutine parked on the pipe: the bubble
	// would report a deadlock instead of the failure.
	t.Cleanup(func() {
		_ = clientEnd.Close()
		_ = serverEnd.Close()
	})
	s := &stallSession{server: testserver.NewConn(t, serverEnd), served: make(chan struct{})}
	go func() {
		defer close(s.served)
		if _, err := s.server.Handshake(testserver.HandshakeConfig{
			SDP: stallSDP, SessionID: testSessionID, SessionTimeout: timeout,
		}); err != nil {
			t.Errorf("handshake: %v", err)
			_ = serverEnd.Close()
			return
		}
		then(s)
	}()

	cfg.URL = "rtsp://camera.test/stream"
	c, err := rtsp.DialOver(t.Context(), cfg, clientEnd)
	if err != nil {
		t.Fatalf("DialOver: %v", err)
	}
	s.client = c
	time.Sleep(stallDialToPlay)
	describeSetupPlay(t, c, nil)
	s.start = time.Now()
	return s
}

// sinceStart returns when, after Play, the server noted each of times.
func (s *stallSession) sinceStart(times []time.Time) []time.Duration {
	out := make([]time.Duration, len(times))
	for i, at := range times {
		out[i] = at.Sub(s.start)
	}
	return out
}

// serve runs the server side until the client leaves: it answers keepalives and
// notes when they and the Receiver Reports arrive.
func (s *stallSession) serve() {
	defer func() { _ = s.server.Close() }()
	for {
		req, frame, err := s.server.ReadAny()
		switch {
		case err != nil:
			return
		case frame != nil:
			s.reports = append(s.reports, time.Now())
		case req.Method == "TEARDOWN":
			return
		default:
			s.keepalives = append(s.keepalives, time.Now())
			if err := s.server.Respond(req, 200, "OK", nil, nil); err != nil {
				return
			}
		}
	}
}

func (s *stallSession) write(t *testing.T, b []byte) {
	t.Helper()
	if err := s.server.WriteRaw(b); err != nil {
		t.Errorf("server write: %v", err)
	}
}

// closeAndJoin ends the session and returns its terminal cause. After it, no
// callback runs and the server goroutine is gone.
func (s *stallSession) closeAndJoin(t *testing.T) error {
	t.Helper()
	if err := s.client.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	err := s.client.Wait(t.Context())
	<-s.served
	return err
}

// A link that stalls for less than ReadIdle and then delivers everything at once
// costs nothing: every frame arrives in order and unchanged, on the sender's
// timeline. That also holds when the sender had to drop audio meanwhile, which
// leaves the sequence numbers contiguous and shows only in the timestamps.
func TestStallThenBurst(t *testing.T) {
	const (
		stall   = 19 * time.Second
		stalled = int(stall / stallFrameTime) // packets the sender produces meanwhile
		holeAt  = 500                         // first packet after the dropped audio
	)
	for _, tc := range []struct {
		name    string
		dropped int // packets the sender dropped just before packet holeAt
	}{
		{"nothing dropped", 0},
		{"sender dropped 4 s", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mediaTime := func(i int) time.Duration {
				if i >= holeAt {
					i += tc.dropped
				}
				return time.Duration(i) * stallFrameTime
			}
			synctest.Test(t, func(t *testing.T) {
				var frames []audiostream.Frame
				s := playInBubble(t, 10, &rtsp.Config{
					ReadIdle: 20 * time.Second,
					OnFrame:  func(f audiostream.Frame) { frames = append(frames, rtsp.CopyFrame(&f)) },
				})
				s.write(t, stallPacket(t, 0, 0))
				time.Sleep(stall)

				var burst []byte
				last := stalled - tc.dropped
				for i := 1; i <= last; i++ {
					burst = append(burst, stallPacket(t, i, mediaTime(i))...)
					if i == 250 {
						burst = append(burst, stallSenderReport(t, s.start, mediaTime(i))...)
					}
				}
				s.write(t, burst)
				synctest.Wait()
				clock := s.client.Stats().Tracks[0].SenderClock
				if err := s.closeAndJoin(t); !errors.Is(err, audiostream.ErrClosed) {
					t.Errorf("Wait = %v, want ErrClosed", err)
				}

				if len(frames) != last+1 {
					t.Fatalf("delivered %d frames, want %d", len(frames), last+1)
				}
				checkStallFrames(t, frames, mediaTime, clock, s.start)
				// The session kept itself alive on schedule through the stall.
				want := []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second}
				if got := s.sinceStart(s.keepalives); !slices.Equal(got, want) {
					t.Errorf("keepalives at %v, want %v", got, want)
				}
				if got := s.sinceStart(s.reports); !slices.Equal(got, want) {
					t.Errorf("Receiver Reports at %v, want %v", got, want)
				}
			})
		})
	}
}

// checkStallFrames checks every frame against what the sender produced: its bytes,
// its place mediaTime(i) into the stream on both the media and the sender's wall
// clock, that no packet counts as lost, and the audio missing before it.
func checkStallFrames(t *testing.T, frames []audiostream.Frame, mediaTime func(int) time.Duration,
	clock audiostream.SenderClock, start time.Time,
) {
	t.Helper()
	for i := range frames {
		f := &frames[i]
		if !bytes.Equal(f.Data, stallFrame(i)) {
			t.Fatalf("frame %d differs from what was sent", i)
		}
		if f.PTS != mediaTime(i) {
			t.Fatalf("frame %d PTS = %v, want %v", i, f.PTS, mediaTime(i))
		}
		if f.SeqGap != 0 {
			t.Fatalf("frame %d SeqGap = %d, want 0", i, f.SeqGap)
		}
		// What the sender dropped is missing before the frame that follows it, and
		// audio that only came late is not missing at all.
		wantGap := time.Duration(0)
		if i > 0 {
			wantGap = mediaTime(i) - mediaTime(i-1) - stallFrameTime
		}
		if f.MediaGap != wantGap {
			t.Fatalf("frame %d MediaGap = %v, want %v", i, f.MediaGap, wantGap)
		}
		if got := clock.WallClock(f.RTPTime).Sub(start); (got - f.PTS).Abs() > time.Microsecond {
			t.Fatalf("frame %d was captured %v after the start, want %v", i, got, f.PTS)
		}
	}
}

// stallSenderReport returns a Sender Report, interleaved on channel 1, that ties
// the media mediaTime into the stream to the wall clock of a sender that started
// at start.
func stallSenderReport(t *testing.T, start time.Time, mediaTime time.Duration) []byte {
	t.Helper()
	sr := rtp.SenderReport{
		SSRC:         stallSSRC,
		NTPTimestamp: rtp.NTPFromTime(start.Add(mediaTime)),
		RTPTimestamp: uint32(mediaTime / stallFrameTime * stallFrameTicks),
	}
	raw, err := rtsp.MarshalInterleaved(1, sr.Marshal())
	if err != nil {
		t.Fatalf("marshal sender report: %v", err)
	}
	return raw
}

// Any interleaved frame shows that the peer is alive, also one on a channel this
// client never bound. A peer that only answers keepalives is dead for a consumer,
// and is reported exactly ReadIdle after its last frame. The times keep the
// timeout off the 5 s keepalive ticks: with both due at the same instant either
// could come first.
func TestStallPastReadIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readIdle = 8 * time.Second
		s := playInBubble(t, 10, &rtsp.Config{ReadIdle: readIdle})
		time.Sleep(time.Second)
		s.write(t, stallPacket(t, 0, 0))
		for range 3 {
			time.Sleep(5 * time.Second)
			if err := s.server.InjectFrame(9, []byte{1}); err != nil {
				t.Errorf("inject on an unbound channel: %v", err)
			}
		}
		lastFrame := time.Now()

		// Bounded, because a watchdog that never fires would keep fake time running.
		ctx, cancel := context.WithTimeout(t.Context(), 10*readIdle)
		defer cancel()
		if err := s.client.Wait(ctx); !errors.Is(err, audiostream.ErrReadTimeout) {
			t.Errorf("Wait = %v, want ErrReadTimeout", err)
		}
		if got := time.Since(lastFrame); got != readIdle {
			t.Errorf("session ended %v after the last frame, want %v", got, readIdle)
		}
		<-s.served
		if n := len(s.keepalives); n == 0 || s.keepalives[n-1].Before(lastFrame) {
			t.Errorf("keepalives at %v after Play, want one during the silence", s.sinceStart(s.keepalives))
		}
	})
}

// Time spent inside OnFrame is not silence from the peer: a callback longer than
// ReadIdle must not end a session whose next frame is already waiting.
func TestSlowCallbackDoesNotEndSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := 0
		// The long session timeout keeps keepalives out of the callback.
		s := playInBubble(t, 120, &rtsp.Config{
			ReadIdle: 20 * time.Second,
			OnFrame: func(audiostream.Frame) {
				frames++
				if frames == 1 {
					time.Sleep(30 * time.Second)
				}
			},
		})
		s.write(t, stallPacket(t, 0, 0))
		// Blocks until the callback has returned and the client reads again.
		s.write(t, stallPacket(t, 1, stallFrameTime))
		synctest.Wait()
		if err := s.closeAndJoin(t); !errors.Is(err, audiostream.ErrClosed) {
			t.Errorf("Wait = %v, want ErrClosed", err)
		}
		if frames != 2 {
			t.Errorf("delivered %d frames, want 2", frames)
		}
	})
}

// askingSession starts a session that ends after readIdle of silence and whose
// server does nothing after PLAY, so that the test decides when it sends a request
// and when it reads the answer.
func askingSession(t *testing.T, readIdle time.Duration, onFrame func(audiostream.Frame)) *stallSession {
	t.Helper()
	s := playThen(t, 600, &rtsp.Config{ReadIdle: readIdle, OnFrame: onFrame}, func(*stallSession) {})
	<-s.served
	return s
}

func (s *stallSession) ask(t *testing.T) {
	t.Helper()
	if _, err := s.server.SendServerRequest("OPTIONS", "rtsp://camera.test/stream", nil); err != nil {
		t.Errorf("server request: %v", err)
	}
}

// readAnswers reads the client's answers until the client sends a request, its
// TEARDOWN, and then hangs up.
func (s *stallSession) readAnswers() {
	for {
		if _, err := s.server.ReadResponse(); err != nil {
			_ = s.server.Close()
			return
		}
	}
}

// wantTimeoutAt waits for the watchdog and checks that it ended the session
// exactly at after Play.
func (s *stallSession) wantTimeoutAt(t *testing.T, at time.Duration) {
	t.Helper()
	// Bounded, because a watchdog that never fires would keep fake time running.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := s.client.Wait(ctx); !errors.Is(err, audiostream.ErrReadTimeout) {
		t.Errorf("Wait = %v, want ErrReadTimeout", err)
	}
	if got := time.Since(s.start); got != at {
		t.Errorf("session ended %v after Play, want %v", got, at)
	}
}

// Time the client spends on a blocked answer is not silence from the peer. There
// are 1.5 s of silence, 2 s in which nobody reads the answer, and 0.4 s more of
// silence: a frame that comes then is in time for a ReadIdle of 2 s. The answer
// ends before the first Receiver Report is due at 5 s, because a goroutine that
// waits for the write lock would stop fake time.
func TestBlockedAnswerIsNotSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := 0
		s := askingSession(t, 2*time.Second, func(audiostream.Frame) { frames++ })
		time.Sleep(1500 * time.Millisecond)
		s.ask(t)
		time.Sleep(2 * time.Second)
		go s.readAnswers()
		time.Sleep(400 * time.Millisecond)
		s.write(t, stallPacket(t, 0, 0))
		s.wantTimeoutAt(t, 5900*time.Millisecond)
		if frames != 1 {
			t.Errorf("delivered %d frames, want 1", frames)
		}
	})
}

// A peer that sends requests and no media is dead for a consumer, so its requests
// do not restart the wait.
func TestServerRequestIsNoSignOfLife(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := askingSession(t, 8*time.Second, nil)
		go s.readAnswers()
		for range 2 {
			time.Sleep(3 * time.Second)
			s.ask(t)
		}
		s.wantTimeoutAt(t, 8*time.Second)
	})
}

// A callback that ends the reader goroutine, as t.FailNow in a consumer's test
// does, ends the session with a cause, also without a watchdog.
func TestGoexitInCallbackEndsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := playInBubble(t, 120, &rtsp.Config{OnFrame: func(audiostream.Frame) { runtime.Goexit() }})
		s.write(t, stallPacket(t, 0, 0))
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := s.client.Wait(ctx); !errors.Is(err, audiostream.ErrCallbackExit) {
			t.Errorf("Wait = %v, want ErrCallbackExit", err)
		}
		<-s.served
	})
}

// The same over real sockets, where the backlog waits in the kernel's buffers
// and the poller refuses a read whose deadline has passed even though data is
// there.
func TestBacklogThroughSocketBuffers(t *testing.T) {
	t.Parallel()
	const (
		readIdle = time.Second
		backlog  = 2000
	)
	inCallback := make(chan struct{})
	s := testserver.New(t, testserver.Options{Handle: func(sc *testserver.ServerConn) {
		if _, err := sc.Handshake(testserver.HandshakeConfig{
			SDP: stallSDP, SessionID: testSessionID, SessionTimeout: testTimeoutS,
		}); err != nil {
			return
		}
		if err := sc.WriteRaw(stallPacket(t, 0, 0)); err != nil {
			t.Errorf("write the first packet: %v", err)
			return
		}
		select {
		case <-inCallback:
		case <-t.Context().Done(): // the test failed before the first frame arrived
			return
		}
		var burst []byte
		for i := 1; i <= backlog; i++ {
			burst = append(burst, stallPacket(t, i, time.Duration(i)*stallFrameTime)...)
		}
		if err := sc.WriteRaw(burst); err != nil {
			t.Errorf("write the backlog: %v", err)
			return
		}
		drainRequests(sc)
	}})

	// Buffered for every frame, so only the first callback is slow.
	frames := make(chan audiostream.Frame, backlog+1)
	c, err := rtsp.Dial(t.Context(), rtsp.Config{
		URL: s.URL("/stream"), Timeout: testTimeout, ReadIdle: readIdle,
		OnFrame: func(f audiostream.Frame) {
			if f.PTS == 0 {
				close(inCallback)
				time.Sleep(readIdle + 300*time.Millisecond)
			}
			frames <- rtsp.CopyFrame(&f)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer closeAndWait(t, c)
	describeSetupPlay(t, c, nil)

	for i := range backlog + 1 {
		select {
		case f := <-frames:
			if !bytes.Equal(f.Data, stallFrame(i)) || f.SeqGap != 0 {
				t.Fatalf("frame %d differs from what was sent (SeqGap %d)", i, f.SeqGap)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("frame %d never arrived", i)
		}
	}
}
