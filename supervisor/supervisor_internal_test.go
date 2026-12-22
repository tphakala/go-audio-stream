package supervisor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
)

// errFlaky is a retryable session-ending error the fakes return to trigger a
// reconnect. DefaultRetryable treats it as retryable (it is none of the
// terminal sentinels).
var errFlaky = errors.New("supervisor_test: flaky connection lost")

// errPermanent is a non-retryable error a custom Retryable rejects, to drive
// the StateFailed path.
var errPermanent = errors.New("supervisor_test: permanent failure")

// urlOne and urlTwo are the identity URLs of the first and second fake session,
// reused across the live/gap Stats/Info assertions.
const (
	urlOne = "rtsp://one/stream"
	urlTwo = "rtsp://two/stream"
)

// fakeSource is an rtsp-free audiostream.Source for tests. Wait either returns
// its programmed error immediately or blocks until block is closed (or ctx
// cancels); entered is closed the first time Wait runs, so a test can rendezvous
// on the source becoming live. When panicOnWait is set, Wait panics after
// signalling entered, with a lock held, simulating a source that blows up
// mid-session so the recoverRun live-source-close branch can be exercised.
type fakeSource struct {
	id          int
	waitErr     error
	panicOnWait bool
	panicLock   sync.Mutex
	block       chan struct{}
	entered     chan struct{}
	enterOnce   sync.Once
	closeCount  atomic.Int32
	closed      chan struct{} // closed by the first Close
	stats       audiostream.Stats
	info        audiostream.SourceInfo
}

var _ audiostream.Source = (*fakeSource)(nil)

func newFakeSource(id int) *fakeSource {
	return &fakeSource{id: id, entered: make(chan struct{}), closed: make(chan struct{})}
}

func (f *fakeSource) Wait(ctx context.Context) error {
	f.enterOnce.Do(func() { close(f.entered) })
	if f.panicOnWait {
		f.panicLock.Lock() // never released, so a second Wait would block for good
		panic("fakeSource: Wait boom")
	}
	if f.block != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.block:
			return f.waitErr
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return f.waitErr
	}
}

func (f *fakeSource) Close() error {
	if f.closeCount.Add(1) == 1 {
		close(f.closed)
	}
	return nil
}

func (f *fakeSource) Stats() audiostream.Stats {
	// Honor the freshly-allocated contract so a caller cannot corrupt the fake.
	return audiostream.Stats{CapturedAt: f.stats.CapturedAt, Tracks: maps.Clone(f.stats.Tracks)}
}

func (f *fakeSource) Info() audiostream.SourceInfo { return f.info }

// factoryStep scripts one Factory invocation: a source to return, or an error,
// optionally blocking until block is closed (honoring ctx), with entered closed
// on the first invocation of this step so a test can rendezvous on the gap.
type factoryStep struct {
	src     *fakeSource
	err     error
	block   chan struct{}
	entered chan struct{}
	once    sync.Once
}

// fakeFactory serves scripted steps in order; the final step repeats once the
// script is exhausted. It counts invocations and records every source it
// actually returned, so a test can assert each was Closed exactly once.
type fakeFactory struct {
	mu    sync.Mutex
	steps []*factoryStep
	idx   int
	calls atomic.Int32
	made  []*fakeSource
}

func (ff *fakeFactory) make(ctx context.Context) (audiostream.Source, error) {
	ff.calls.Add(1)
	ff.mu.Lock()
	step := ff.steps[ff.idx]
	if ff.idx < len(ff.steps)-1 {
		ff.idx++
	}
	ff.mu.Unlock()

	step.once.Do(func() {
		if step.entered != nil {
			close(step.entered)
		}
	})
	if step.block != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-step.block:
		}
	}
	if step.err != nil {
		return nil, step.err
	}
	if step.src == nil {
		// Return an untyped nil interface, as a real Factory bug would, rather
		// than a typed (*fakeSource)(nil) that would read as non-nil.
		//nolint:nilnil // deliberately simulates a contract-violating Factory to exercise the nil-source guard.
		return nil, nil
	}
	ff.mu.Lock()
	ff.made = append(ff.made, step.src)
	ff.mu.Unlock()
	return step.src, nil
}

func (ff *fakeFactory) callCount() int { return int(ff.calls.Load()) }

func (ff *fakeFactory) sources() []*fakeSource {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return slices.Clone(ff.made)
}

// fakeClock drives time deterministically. In auto mode (the default) sleep
// records the duration and returns immediately; in manual mode it blocks on
// wake so a test can step the backoff one delay at a time. Every sleep reports
// its duration on entered (buffered) so a test can observe each backoff.
type fakeClock struct {
	mu      sync.Mutex
	slept   []time.Duration
	randVal float64
	auto    bool
	entered chan time.Duration
	wake    chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		randVal: 0.5,
		auto:    true,
		entered: make(chan time.Duration, 64),
		wake:    make(chan struct{}),
	}
}

func (c *fakeClock) sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.slept = append(c.slept, d)
	auto := c.auto
	c.mu.Unlock()
	select {
	case c.entered <- d:
	default:
	}
	if auto {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.wake:
		return nil
	}
}

func (c *fakeClock) rand() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.randVal
}

func (c *fakeClock) durations() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.slept)
}

// stateRecorder collects every StateChange delivered to OnState under a lock,
// since OnState runs on the supervising goroutine while the test reads from its
// own.
type stateRecorder struct {
	mu      sync.Mutex
	changes []StateChange
}

func (r *stateRecorder) onState(sc StateChange) {
	r.mu.Lock()
	r.changes = append(r.changes, sc)
	r.mu.Unlock()
}

func (r *stateRecorder) states() []State {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]State, len(r.changes))
	for i, c := range r.changes {
		out[i] = c.State
	}
	return out
}

func (r *stateRecorder) snapshot() []StateChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.changes)
}

// --- test helpers ---

// mustWait waits for the supervisor to end, failing on a hang, and checks the
// terminal cause matches want (when want is non-nil).
func mustWait(t *testing.T, s *Supervisor, want error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.Wait(t.Context()) }()
	select {
	case err := <-done:
		if want != nil && !errors.Is(err, want) {
			t.Fatalf("Wait = %v, want error matching %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return within 5s")
	}
}

func awaitClose(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func awaitSleep(t *testing.T, c *fakeClock) time.Duration {
	t.Helper()
	select {
	case d := <-c.entered:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a backoff sleep")
		return 0
	}
}

// --- tests ---

// TestSupervisorImplementsSource confirms the compile-time assertion is backed
// by a usable value through the interface.
func TestSupervisorImplementsSource(t *testing.T) {
	t.Parallel()
	src := newFakeSource(1)
	src.block = make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	var s audiostream.Source = New(Config{Factory: ff.make})
	awaitClose(t, src.entered, "first Wait entry")
	if err := s.Close(); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}
	sup, ok := s.(*Supervisor)
	if !ok {
		t.Fatalf("s is %T, want *Supervisor", s)
	}
	mustWait(t, sup, audiostream.ErrClosed)
}

// TestNewNilFactoryPanics confirms a nil Factory is rejected loudly at
// construction rather than deferred to a later nil call.
func TestNewNilFactoryPanics(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Fatal("New with a nil Factory did not panic")
		}
	}()
	_ = New(Config{})
}

// TestDefaultRetryable pins the terminal set and the retryable default,
// including a nil (clean end) treated as retryable.
func TestDefaultRetryable(t *testing.T) {
	t.Parallel()
	terminal := []error{
		context.Canceled,
		context.DeadlineExceeded,
		audiostream.ErrClosed,
		audiostream.ErrRedirect,
		audiostream.ErrCallbackExit,
		&audiostream.RedirectError{Location: "rtsp://elsewhere/stream"},
	}
	for _, err := range terminal {
		if DefaultRetryable(err) {
			t.Errorf("DefaultRetryable(%v) = true, want false (terminal)", err)
		}
	}
	retryable := []error{nil, errFlaky, audiostream.ErrReadTimeout, errors.New("boom")}
	for _, err := range retryable {
		if !DefaultRetryable(err) {
			t.Errorf("DefaultRetryable(%v) = false, want true (retryable)", err)
		}
	}
}

// TestRealClockSleepCancel confirms the production clock returns ctx.Err() when
// the context cancels before the duration elapses.
func TestRealClockSleepCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (realClock{}).sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep on cancelled ctx = %v, want context.Canceled", err)
	}
	// A completed short sleep returns nil.
	if err := (realClock{}).sleep(t.Context(), time.Millisecond); err != nil {
		t.Errorf("completed sleep = %v, want nil", err)
	}
}

// TestHappyReconnectStateOrder exercises one full reconnect and pins the OnState
// order [Connecting, Connected, Reconnecting, Connecting, Connected], terminated
// by Close with a final Closed.
func TestHappyReconnectStateOrder(t *testing.T) {
	t.Parallel()
	rec := &stateRecorder{}
	clk := newFakeClock()

	src1 := newFakeSource(1)
	src1.waitErr = errFlaky // ends immediately, retryable -> reconnect
	src2 := newFakeSource(2)
	src2.block = make(chan struct{}) // stays live until Close

	ff := &fakeFactory{steps: []*factoryStep{{src: src1}, {src: src2}}}
	s := newWithClock(Config{Factory: ff.make, OnState: rec.onState}, clk)

	awaitClose(t, src2.entered, "second session live")
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	got := rec.states()
	want := []State{StateConnecting, StateConnected, StateReconnecting, StateConnecting, StateConnected}
	if len(got) < len(want)+1 {
		t.Fatalf("states = %v, want the 5-state prefix then Closed", got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("state[%d] = %v, want %v (full: %v)", i, got[i], w, got)
		}
	}
	if last := got[len(got)-1]; last != StateClosed {
		t.Errorf("terminal state = %v, want Closed (full: %v)", last, got)
	}

	// The single reconnect carried Attempt 1 with a non-nil retryable cause and
	// a backoff duration.
	for _, sc := range rec.snapshot() {
		if sc.State == StateReconnecting {
			if sc.Attempt != 1 {
				t.Errorf("Reconnecting Attempt = %d, want 1", sc.Attempt)
			}
			if !errors.Is(sc.Err, errFlaky) {
				t.Errorf("Reconnecting Err = %v, want errFlaky", sc.Err)
			}
			if sc.Backoff <= 0 {
				t.Errorf("Reconnecting Backoff = %v, want > 0", sc.Backoff)
			}
		}
	}
}

// TestBackoffEscalation drives the manual clock and an always-failing factory,
// confirming the backoff durations escalate exactly as the schedule computes and
// that the attempt counter climbs (no Connected to reset it).
func TestBackoffEscalation(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	clk.auto = false // step one backoff at a time

	ff := &fakeFactory{steps: []*factoryStep{{err: errFlaky}}} // repeats forever
	s := newWithClock(Config{
		Factory: ff.make,
		Backoff: BackoffConfig{Base: 100 * time.Millisecond, Max: 2 * time.Second, Factor: 2.0},
	}, clk)

	for i := 1; i <= 6; i++ {
		got := awaitSleep(t, clk)
		want := s.backoff.delay(i, clk.randVal)
		if got != want {
			t.Errorf("backoff[attempt=%d] = %v, want %v", i, got, want)
		}
		clk.wake <- struct{}{} // release this sleep, advancing to the next attempt
	}

	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	// The recorded durations are strictly non-decreasing and reach the cap.
	ds := clk.durations()
	for i := 1; i < len(ds) && i < 6; i++ {
		if ds[i] < ds[i-1] {
			t.Errorf("backoff went backwards: ds[%d]=%v < ds[%d]=%v", i, ds[i], i-1, ds[i-1])
		}
	}
}

// TestCloseDuringBackoff confirms a Close while a backoff sleep is in flight
// interrupts the sleep, ends with ErrClosed, and does not call the Factory again.
func TestCloseDuringBackoff(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	clk.auto = false // hold the sleep so we can Close mid-backoff

	src := newFakeSource(1)
	src.waitErr = errFlaky // one session, ends immediately -> backoff
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	awaitSleep(t, clk) // backoff has begun; the sleep is parked
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	if got := ff.callCount(); got != 1 {
		t.Errorf("Factory calls = %d, want 1 (no reconnect after Close during backoff)", got)
	}
	if s.State() != StateClosed {
		t.Errorf("State = %v, want Closed", s.State())
	}
}

// TestCloseDuringLiveSession confirms a Close while a source is live closes that
// source exactly once and ends with ErrClosed.
func TestCloseDuringLiveSession(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	src := newFakeSource(1)
	src.block = make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	awaitClose(t, src.entered, "session live")
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	if got := src.closeCount.Load(); got != 1 {
		t.Errorf("source Close count = %d, want 1", got)
	}
}

// TestWaitContextCancel confirms cancelling the context passed to Wait ends the
// supervisor and returns context.Canceled.
func TestWaitContextCancel(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	src := newFakeSource(1)
	src.block = make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)
	awaitClose(t, src.entered, "session live")

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	if err := s.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Wait = %v, want context.Canceled", err)
	}
	if s.State() != StateClosed {
		t.Errorf("State = %v, want Closed", s.State())
	}
}

// TestPermanentErrorDefault confirms a non-retryable error under DefaultRetryable
// ends with StateFailed and no backoff.
func TestPermanentErrorDefault(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	// A redirect is terminal under DefaultRetryable.
	ff := &fakeFactory{steps: []*factoryStep{{err: &audiostream.RedirectError{Location: "rtsp://other/stream"}}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	mustWait(t, s, audiostream.ErrRedirect)
	if s.State() != StateFailed {
		t.Errorf("State = %v, want Failed", s.State())
	}
	if got := len(clk.durations()); got != 0 {
		t.Errorf("backoff sleeps = %d, want 0 (no retry on a terminal error)", got)
	}
	if got := ff.callCount(); got != 1 {
		t.Errorf("Factory calls = %d, want 1", got)
	}
}

// TestPermanentErrorCustomRetryable confirms a custom Retryable can classify an
// otherwise-retryable-looking error as terminal.
func TestPermanentErrorCustomRetryable(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	ff := &fakeFactory{steps: []*factoryStep{{err: errPermanent}}}
	retryable := func(err error) bool { return !errors.Is(err, errPermanent) }
	s := newWithClock(Config{Factory: ff.make, Retryable: retryable}, clk)

	mustWait(t, s, errPermanent)
	if s.State() != StateFailed {
		t.Errorf("State = %v, want Failed", s.State())
	}
	if got := len(clk.durations()); got != 0 {
		t.Errorf("backoff sleeps = %d, want 0", got)
	}
}

// TestFactoryRetryThenSuccess confirms a retryable Factory error backs off and
// the next call's success connects, resetting the attempt counter.
func TestFactoryRetryThenSuccess(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	src := newFakeSource(2)
	src.block = make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{err: errFlaky}, {src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	awaitClose(t, src.entered, "success after one retry")
	if s.State() != StateConnected {
		t.Errorf("State = %v, want Connected", s.State())
	}
	if got := ff.callCount(); got != 2 {
		t.Errorf("Factory calls = %d, want 2", got)
	}
	if got := len(clk.durations()); got != 1 {
		t.Errorf("backoff sleeps = %d, want 1", got)
	}
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)
}

// TestNilSourceIsRetried confirms a contract-violating Factory that returns no
// source and no error degrades to a reconnect attempt (a clear cause, a
// backoff) rather than a nil-pointer crash.
func TestNilSourceIsRetried(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	src := newFakeSource(1)
	src.block = make(chan struct{})
	nilStep := &factoryStep{} // src nil, err nil: contract violation
	ff := &fakeFactory{steps: []*factoryStep{nilStep, {src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	awaitClose(t, src.entered, "recovery after a nil source")
	if s.State() != StateConnected {
		t.Errorf("State = %v, want Connected", s.State())
	}
	if got := len(clk.durations()); got != 1 {
		t.Errorf("backoff sleeps = %d, want 1 (the nil source was retried once)", got)
	}
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)
}

// TestStatsInfoZeroBeforeConnect confirms Stats and Info return the zero value
// before the first source connects.
func TestStatsInfoZeroBeforeConnect(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	entered := make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{block: make(chan struct{}), entered: entered}}}
	s := newWithClock(Config{Factory: ff.make}, clk)
	awaitClose(t, entered, "factory entered (still connecting)")

	if st := s.Stats(); len(st.Tracks) != 0 || !st.CapturedAt.IsZero() {
		t.Errorf("Stats before connect = %+v, want zero", st)
	}
	if info := s.Info(); info != (audiostream.SourceInfo{}) {
		t.Errorf("Info before connect = %+v, want zero", info)
	}

	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)
}

// TestStatsInfoLiveAndGap confirms Stats/Info delegate to the live source while
// connected and return the last session's snapshot during a reconnect gap.
func TestStatsInfoLiveAndGap(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()

	src1 := newFakeSource(1)
	src1.block = make(chan struct{})
	src1.waitErr = errFlaky
	src1.stats = audiostream.Stats{Tracks: map[int]audiostream.TrackStats{0: {Packets: 7}}}
	src1.info = audiostream.SourceInfo{URL: urlOne, Server: "CamOne"}

	gapEntered := make(chan struct{})
	// gapBlock is never closed: the second Factory call parks here until Close
	// cancels its ctx, holding the supervisor in the reconnect gap meanwhile.
	gapBlock := make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{
		{src: src1},
		{block: gapBlock, entered: gapEntered}, // holds the loop in the gap
	}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	// Live: Stats/Info delegate to src1.
	awaitClose(t, src1.entered, "src1 live")
	if got := s.Stats().Tracks[0].Packets; got != 7 {
		t.Errorf("live Stats packets = %d, want 7", got)
	}
	if got := s.Info().URL; got != urlOne {
		t.Errorf("live Info URL = %q, want %q", got, urlOne)
	}

	// End session 1 and let the loop stall on the second (blocking) Factory call.
	close(src1.block)
	awaitClose(t, gapEntered, "reconnect gap")

	if got := s.Stats().Tracks[0].Packets; got != 7 {
		t.Errorf("gap Stats packets = %d, want 7 (last snapshot)", got)
	}
	if got := s.Info().URL; got != urlOne {
		t.Errorf("gap Info URL = %q, want the last snapshot %q", got, urlOne)
	}

	// The gap snapshot must be an independent copy: mutating it cannot corrupt
	// the retained one.
	snap := s.Stats()
	delete(snap.Tracks, 0)
	if got := s.Stats().Tracks[0].Packets; got != 7 {
		t.Errorf("gap Stats after mutating a prior snapshot = %d, want 7", got)
	}

	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)
}

// TestDoubleClose confirms Close is idempotent and Wait still reports ErrClosed.
func TestDoubleClose(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	src := newFakeSource(1)
	src.block = make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)
	awaitClose(t, src.entered, "session live")

	if err := s.Close(); err != nil {
		t.Errorf("first Close = %v, want nil", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
	mustWait(t, s, audiostream.ErrClosed)
	// A third Close after termination is still safe.
	if err := s.Close(); err != nil {
		t.Errorf("post-termination Close = %v, want nil", err)
	}
}

// TestFactoryPanicBecomesFailed confirms a panic in the Factory is recovered
// into a terminal StateFailed rather than crashing the process.
func TestFactoryPanicBecomesFailed(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	factory := func(context.Context) (audiostream.Source, error) {
		panic("factory boom")
	}
	s := newWithClock(Config{Factory: factory}, clk)

	done := make(chan error, 1)
	go func() { done <- s.Wait(t.Context()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Wait after Factory panic = nil, want a non-nil failure")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Factory panic")
	}
	if s.State() != StateFailed {
		t.Errorf("State = %v, want Failed", s.State())
	}
}

// TestLiveSourcePanicClosesSource pins the recoverRun live-source-close branch
// (supervisor.go recoverRun): when a panic escapes while a source is LIVE (here
// the source's Wait panics) rather than during a Factory call, recoverRun must
// Close that live source so it does not leak, cancel the run, and record a
// terminal StateFailed. The existing Factory-panic test panics while current is
// nil, so this distinct branch was untested.
func TestLiveSourcePanicClosesSource(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()

	src := newFakeSource(1)
	src.panicOnWait = true // becomes live, then Wait panics mid-session
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	// The run goroutine must reach a terminal failure and Wait must unblock with
	// a non-nil cause.
	done := make(chan error, 1)
	go func() { done <- s.Wait(t.Context()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Wait after a live-source panic = nil, want a non-nil failure")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after a live-source panic")
	}
	if s.State() != StateFailed {
		t.Errorf("State = %v, want Failed", s.State())
	}
	// recoverRun must have Closed the live source exactly once so it does not leak.
	// The fake clock lets the bound on that expire at once, so it can still be under way.
	awaitClose(t, src.closed, "close of the live source")
	if got := src.closeCount.Load(); got != 1 {
		t.Errorf("live source Close count = %d, want 1 (recoverRun must close it)", got)
	}
}

// brokenSource is a source that fails while it still delivers.
type brokenSource struct {
	lingeringSource
	failWait   int    // how many of the next calls of Wait fail
	fail       func() // how they do, by a panic or by runtime.Goexit
	panicStats bool   // the next Stats panics
	blockStats bool   // Stats takes an hour
	onClose    func(stopped chan struct{})
}

func (b *brokenSource) Wait(ctx context.Context) error {
	if b.failWait > 0 {
		b.failWait--
		b.fail()
	}
	return b.lingeringSource.Wait(ctx)
}

func (b *brokenSource) Stats() audiostream.Stats {
	if b.panicStats {
		b.panicStats = false
		panic("brokenSource: Stats boom")
	}
	if b.blockStats {
		time.Sleep(time.Hour)
	}
	return b.lingeringSource.Stats()
}

func (b *brokenSource) Close() error {
	_ = b.fakeSource.Close()
	if b.onClose != nil {
		b.onClose(b.stopped)
	}
	return nil
}

// When the source itself ends the run loop, the supervisor ends once the source has
// stopped, so that no frame comes after Wait, but it does not wait for longer than
// stopTimeout. When Wait fails every time, nothing tells when the source has stopped,
// and it does not wait. When OnState ends the loop, the limit is only for the stats.
// Stats and Info are those of the last source, or zero when it did not get to report
// them, but never those of the session before.
func TestSourceFailureStop(t *testing.T) {
	t.Parallel()
	boom := func() { panic("brokenSource: Wait boom") }
	closeBoom := func(chan struct{}) { panic("brokenSource: Close boom") }
	closeBlocks := func(stopped chan struct{}) { <-stopped }
	for _, tc := range []struct {
		name      string
		src       brokenSource
		stopAfter time.Duration
		want      time.Duration
		exit      bool // OnState ends the loop, before the source is waited for
	}{
		{"Wait panics, the source stops", brokenSource{failWait: 1, fail: boom}, time.Second, time.Second, false},
		{"Wait panics, the source does not stop", brokenSource{failWait: 1, fail: boom}, time.Hour, stopTimeout, false},
		{"Wait panics every time", brokenSource{failWait: 2, fail: boom}, time.Second, 0, false},
		{"Wait panics, Close does not return", brokenSource{failWait: 1, fail: boom, onClose: closeBlocks}, time.Hour, stopTimeout, false},
		{"Wait and Close panic", brokenSource{failWait: 1, fail: boom, onClose: closeBoom}, time.Second, time.Second, false},
		{"only Close panics", brokenSource{onClose: closeBoom}, time.Second, time.Second, false},
		{"Stats panics after the session", brokenSource{panicStats: true}, time.Second, time.Second, false},
		{"Stats panics after the session, Close does not return", brokenSource{panicStats: true, onClose: func(chan struct{}) { time.Sleep(time.Hour) }}, time.Second, time.Second + stopTimeout, false},
		{"Wait exits, the source stops", brokenSource{failWait: 1, fail: runtime.Goexit}, time.Second, time.Second, false},
		{"Wait exits, the source does not stop", brokenSource{failWait: 1, fail: runtime.Goexit}, time.Hour, stopTimeout, false},
		{"Wait exits every time", brokenSource{failWait: 2, fail: runtime.Goexit}, time.Second, 0, false},
		{"Wait exits, Close does not return", brokenSource{failWait: 1, fail: runtime.Goexit, onClose: closeBlocks}, time.Hour, stopTimeout, false},
		{"Wait exits, Stats does not return", brokenSource{failWait: 1, fail: runtime.Goexit, blockStats: true}, time.Second, stopTimeout, false},
		{"Wait exits every time, Stats does not return", brokenSource{failWait: 2, fail: runtime.Goexit, blockStats: true}, time.Second, stopTimeout, false},
		{"OnState exits, the source takes long to stop", brokenSource{}, time.Hour, time.Hour, true},
		{"OnState exits, Wait panics", brokenSource{failWait: 1, fail: boom}, time.Second, 0, true},
		{"OnState exits, Stats does not return", brokenSource{blockStats: true}, time.Second, time.Second + stopTimeout, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				before := newFakeSource(1)
				before.waitErr = errFlaky
				before.info = audiostream.SourceInfo{URL: urlOne}
				before.stats.Tracks = map[int]audiostream.TrackStats{0: {Packets: 1}}
				src := &tc.src
				src.lingeringSource = lingeringSource{newFakeSource(2), make(chan struct{})}
				src.info = audiostream.SourceInfo{URL: urlTwo}
				src.stats.Tracks = map[int]audiostream.TrackStats{0: {Packets: 2}}

				var start time.Time
				sources := []audiostream.Source{before, src}
				var log bytes.Buffer
				s := New(Config{Logger: slog.New(slog.NewTextHandler(&log, nil)), Factory: func(context.Context) (audiostream.Source, error) {
					next := sources[0]
					sources = sources[1:]
					if next == src {
						start = time.Now()
						time.AfterFunc(tc.stopAfter, func() { close(src.stopped) })
					}
					return next, nil
				}, OnState: func(sc StateChange) {
					if tc.exit && sc.State == StateConnected && len(sources) == 0 {
						runtime.Goexit()
					}
				}})
				if err := s.Wait(t.Context()); err == nil {
					t.Error("Wait = nil, want the failure as the cause")
				}
				if got := time.Since(start); got != tc.want {
					t.Errorf("ended after %v, want %v", got, tc.want)
				}
				if s.State() != StateFailed {
					t.Errorf("State = %v, want Failed", s.State())
				}
				if got := src.closeCount.Load(); got != 1 {
					t.Errorf("Close count = %d, want 1", got)
				}
				wantURL, wantPackets := urlTwo, uint64(2)
				gaveUp := tc.want >= stopTimeout && tc.want != tc.stopAfter
				if gaveUp {
					wantURL, wantPackets = "", 0
				}
				if got := strings.Contains(log.String(), "gave up on a source"); got != gaveUp {
					t.Errorf("logged that it gave up: %t, want %t", got, gaveUp)
				}
				if got := s.Info().URL; got != wantURL {
					t.Errorf("Info().URL = %q, want %q", got, wantURL)
				}
				if got := s.Stats().Tracks[0].Packets; got != wantPackets {
					t.Errorf("Stats: Packets = %d, want %d", got, wantPackets)
				}
				// Whatever blocks for an hour has to be over, or the bubble could not end.
				time.Sleep(3 * time.Hour)
			})
		})
	}
}

// A panic of the live source's Stats or Info reaches whoever asked the supervisor for
// them, and the supervisor goes on.
func TestStatsPanicReachesCaller(t *testing.T) {
	t.Parallel()
	src := &panickingStats{lingeringSource{newFakeSource(1), make(chan struct{})}}
	connected := make(chan struct{})
	s := newWithClock(Config{
		Factory: func(context.Context) (audiostream.Source, error) { return src, nil },
		OnState: func(sc StateChange) {
			if sc.State == StateConnected {
				close(connected)
			}
		},
	}, newFakeClock())
	awaitClose(t, connected, "session live")

	for name, call := range map[string]func(){
		"Stats": func() { s.Stats() },
		"Info":  func() { s.Info() },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			call()
		}()
	}
	if got := s.State(); got != StateConnected {
		t.Errorf("State = %v, want Connected", got)
	}
	_ = s.Close()
	close(src.stopped)
	mustWait(t, s, audiostream.ErrClosed)
}

// panickingStats is a source whose Stats and Info panic on every call.
type panickingStats struct{ lingeringSource }

func (panickingStats) Stats() audiostream.Stats     { panic("panickingStats: Stats boom") }
func (panickingStats) Info() audiostream.SourceInfo { panic("panickingStats: Info boom") }

// TestOnStatePanicRecovered pins the emit panic-recovery branch (supervisor.go
// emit): a panicking Config.OnState callback must be recovered and must not
// disturb the state machine, so the supervisor still reaches a terminal state
// and Wait returns normally. A Logger is supplied so the recovered-panic warning
// branch inside emit executes too.
func TestOnStatePanicRecovered(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// OnState panics on every transition; each call must be recovered by emit.
	onState := func(StateChange) { panic("onState boom") }

	src := newFakeSource(1)
	src.block = make(chan struct{}) // stays live until Close
	ff := &fakeFactory{steps: []*factoryStep{{src: src}}}
	s := newWithClock(Config{Factory: ff.make, OnState: onState, Logger: logger}, clk)

	awaitClose(t, src.entered, "session live despite a panicking OnState")
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	if s.State() != StateClosed {
		t.Errorf("State = %v, want Closed", s.State())
	}
	if !strings.Contains(buf.String(), "recovered panic in OnState callback") {
		t.Errorf("logger output = %q, want it to record the recovered OnState panic", buf.String())
	}
}

// TestOnStateGoexitBecomesFailed covers an OnState that ends the supervising
// goroutine, as t.FailNow in a consumer's test does, first while a source is live
// and then again in the report of that failure. Wait still returns the cause, but
// only once the source has stopped delivering, and a Close meanwhile comes too late
// to replace the cause.
func TestOnStateGoexitBecomesFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := lingeringSource{newFakeSource(1), make(chan struct{})}
		src.stats.Tracks = map[int]audiostream.TrackStats{0: {Packets: 7}}
		factory := func(context.Context) (audiostream.Source, error) { return src, nil }
		s := New(Config{Factory: factory, OnState: func(sc StateChange) {
			if sc.State != StateConnecting {
				runtime.Goexit()
			}
		}})

		time.Sleep(2 * stopTimeout) // the limit for a failed source does not apply
		select {
		case <-s.done:
			t.Error("the supervisor ended while its source was still running")
		default:
		}
		_ = s.Close()
		close(src.stopped)
		mustWait(t, s, audiostream.ErrCallbackExit)
		if s.State() != StateFailed {
			t.Errorf("State = %v, want Failed", s.State())
		}
		if got := src.closeCount.Load(); got != 1 {
			t.Errorf("live source Close count = %d, want 1", got)
		}
		if got := s.Stats().Tracks[0].Packets; got != 7 {
			t.Errorf("Stats after the end: Packets = %d, want the last session's 7", got)
		}
	})
}

// TestSourceWaitGoexitBecomesFailed covers a source whose own Wait ends the
// goroutine that calls it, each time: the supervisor still reports the failure.
func TestSourceWaitGoexitBecomesFailed(t *testing.T) {
	t.Parallel()
	factory := func(context.Context) (audiostream.Source, error) { return exitingSource{newFakeSource(1)}, nil }
	rec := &stateRecorder{}
	s := newWithClock(Config{Factory: factory, OnState: rec.onState}, newFakeClock())
	mustWait(t, s, audiostream.ErrCallbackExit)
	if got, want := rec.states(), []State{StateConnecting, StateConnected, StateFailed}; !slices.Equal(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
}

// exitingSource is a source whose Wait calls runtime.Goexit.
type exitingSource struct{ *fakeSource }

func (exitingSource) Wait(context.Context) error {
	runtime.Goexit()
	return nil
}

// TestCloseBeforeOnStateGoexitWins covers an OnState that closes the supervisor and
// then ends its goroutine: the first cause wins, and the state agrees with it.
func TestCloseBeforeOnStateGoexitWins(t *testing.T) {
	t.Parallel()
	ff := &fakeFactory{steps: []*factoryStep{{src: newFakeSource(1)}}}
	var s *Supervisor
	assigned := make(chan struct{})
	s = newWithClock(Config{Factory: ff.make, OnState: func(sc StateChange) {
		if sc.State == StateConnected {
			<-assigned
			_ = s.Close()
			runtime.Goexit()
		}
	}}, newFakeClock())
	close(assigned)

	mustWait(t, s, audiostream.ErrClosed)
	if s.State() != StateClosed {
		t.Errorf("State = %v, want Closed", s.State())
	}
}

// lingeringSource is a source whose OnFrame is still running when it is told to
// end: its Wait returns once stopped is closed, whatever its context does.
type lingeringSource struct {
	*fakeSource
	stopped chan struct{}
}

func (l lingeringSource) Wait(ctx context.Context) error {
	<-l.stopped
	return ctx.Err()
}

// TestCloseDuringFactoryErrorBackoff pins the FIRST backoffSleep call site
// (supervisor.go loop, the Factory-error branch). TestCloseDuringBackoff reaches
// backoff only after a session (Wait) failure, the SECOND site. Here the Factory
// itself fails with a retryable error and a Close arrives while the ensuing
// backoff sleep is parked: the sleep must be interrupted, Wait must return
// ErrClosed, the Factory must not be called again, and StateClosed must be the
// terminal phase.
func TestCloseDuringFactoryErrorBackoff(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	clk.auto = false // hold the sleep so we can Close mid-backoff

	// The Factory fails outright, so the first backoffSleep site drives the wait.
	ff := &fakeFactory{steps: []*factoryStep{{err: errFlaky}}}
	s := newWithClock(Config{Factory: ff.make}, clk)

	awaitSleep(t, clk) // the Factory-error backoff has begun; the sleep is parked
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	if got := ff.callCount(); got != 1 {
		t.Errorf("Factory calls = %d, want 1 (no reconnect after Close during the factory-error backoff)", got)
	}
	if got := len(clk.durations()); got != 1 {
		t.Errorf("backoff sleeps = %d, want 1 (the interrupted factory-error backoff)", got)
	}
	if s.State() != StateClosed {
		t.Errorf("State = %v, want Closed", s.State())
	}
}

// TestStateString pins State.String for every named state and the out-of-range
// default fallback used by logs and diagnostics.
func TestStateString(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state State
		want  string
	}{
		{StateConnecting, "connecting"},
		{StateConnected, "connected"},
		{StateReconnecting, "reconnecting"},
		{StateClosed, "closed"},
		{StateFailed, "failed"},
		{State(99), "State(99)"}, // out-of-range default fallback
	}
	for _, tc := range cases {
		if got := tc.state.String(); got != tc.want {
			t.Errorf("State(%d).String() = %q, want %q", int(tc.state), got, tc.want)
		}
	}
}

// TestLoggerBranchesExercised drives the s.logger != nil branches in
// backoffSleep (the reconnect-scheduling Debug record) and recoverRun (the
// recovered-panic Warning record) with a real *slog.Logger, asserting the run
// stays healthy and both records are written. A retryable Factory error forces a
// backoff, then a live source whose Wait panics forces a recovered panic.
func TestLoggerBranchesExercised(t *testing.T) {
	t.Parallel()
	clk := newFakeClock() // auto sleep: the backoff returns immediately

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	boom := newFakeSource(2)
	boom.panicOnWait = true
	ff := &fakeFactory{steps: []*factoryStep{{err: errFlaky}, {src: boom}}}
	s := newWithClock(Config{Factory: ff.make, Logger: logger}, clk)

	// The recovered live-source panic ends the run at StateFailed; Wait must
	// unblock with a non-nil cause.
	done := make(chan error, 1)
	go func() { done <- s.Wait(t.Context()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Wait = nil, want a non-nil failure")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return")
	}
	if s.State() != StateFailed {
		t.Errorf("State = %v, want Failed", s.State())
	}

	out := buf.String()
	if !strings.Contains(out, "scheduling reconnect") {
		t.Errorf("logger output = %q, want the backoffSleep reconnect record", out)
	}
	if !strings.Contains(out, "recovered panic in run loop") {
		t.Errorf("logger output = %q, want the recoverRun panic record", out)
	}
}

// TestNoGoroutineLeak confirms the supervising goroutine settles after Close and
// that every source the Factory produced was Closed exactly once.
func TestNoGoroutineLeak(t *testing.T) {
	// Not parallel: it reads runtime.NumGoroutine, which other parallel tests
	// would perturb.
	src1 := newFakeSource(1)
	src1.waitErr = errFlaky
	src2 := newFakeSource(2)
	src2.waitErr = errFlaky
	src3 := newFakeSource(3)
	src3.block = make(chan struct{})
	ff := &fakeFactory{steps: []*factoryStep{{src: src1}, {src: src2}, {src: src3}}}

	clk := newFakeClock()
	base := runtime.NumGoroutine()

	s := newWithClock(Config{Factory: ff.make}, clk)
	awaitClose(t, src3.entered, "third session live")
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)

	for _, src := range ff.sources() {
		if got := src.closeCount.Load(); got != 1 {
			t.Errorf("source %d Close count = %d, want 1", src.id, got)
		}
	}

	// Allow the supervising goroutine to unwind; poll rather than sleep a fixed
	// amount so a fast machine does not wait needlessly.
	settled := false
	for range 100 {
		if runtime.NumGoroutine() <= base+1 {
			settled = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !settled {
		t.Errorf("goroutines did not settle: base=%d now=%d", base, runtime.NumGoroutine())
	}
}

// TestConcurrentAccessorsDuringReconnect hammers Stats, Info, and State from
// many goroutines while the supervisor flaps through reconnects, then Closes.
// Run under -race, it guards the mu discipline and the current/last handoff.
func TestConcurrentAccessorsDuringReconnect(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()

	// A factory that always returns a fresh source ending immediately, so the
	// supervisor reconnects continuously under the readers.
	var idCounter atomic.Int32
	factory := func(context.Context) (audiostream.Source, error) {
		src := newFakeSource(int(idCounter.Add(1)))
		src.waitErr = errFlaky
		src.stats = audiostream.Stats{Tracks: map[int]audiostream.TrackStats{0: {Packets: 1}}}
		src.info = audiostream.SourceInfo{URL: "rtsp://flap/stream"}
		return src, nil
	}
	s := newWithClock(Config{Factory: factory}, clk)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = s.Stats()
				_ = s.Info()
				_ = s.State()
			}
		})
	}

	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	_ = s.Close()
	mustWait(t, s, audiostream.ErrClosed)
}
