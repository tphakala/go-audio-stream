package httpsource

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/internal/idle"
	"github.com/tphakala/go-audio-stream/internal/mediatime"
)

// readBufSize is the reader's per-read buffer size. The widest sample-frame this
// source accepts (2*maxChannels bytes) divides it, so a single read never
// straddles a frame by more than a partial one, and the per-read byte-swap
// scratch of the same size always fits a full delivery.
const readBufSize = 4096

// Client is a single HTTP progressive audio source. It opens one GET, resolves
// the audio format from the response, and delivers s16le PCM frames to
// Config.OnFrame on its reader goroutine until the stream ends, Close is
// called, or the read-idle watchdog fires.
//
// Close, Wait, Stats, Info and Format are safe from any goroutine; of those, all
// but Wait may be called from inside OnFrame, because Wait blocks until the
// reader goroutine has finished and would deadlock it.
type Client struct {
	cfg   Config
	httpc *http.Client

	// url is the credential-stripped request target, backing Info().URL. server
	// is the response Server header. Both are set in Open before the reader
	// goroutine spawns and never mutated after, so they need no lock.
	url    string
	server string

	// Resolved audio geometry, set by resolveFormat during Open before the
	// reader spawns and immutable after: no lock needed. swap is true when the
	// source is big-endian and each sample must be swapped to little-endian
	// s16le on delivery. frameBytes is 2*channels.
	rate       int
	channels   int
	frameBytes int
	swap       bool

	// Compressed-source state, set by resolveFormat during Open and owned by the
	// reader afterward. codec is non-nil for a compressed source (MP3 or AAC),
	// which makes Format report KindCompressed and the reader frame the body
	// through framer rather than deliver fixed-width PCM. mediaPTS is the running
	// presentation time, advanced one frame's duration per delivered frame.
	codec    audiostream.Codec
	framer   compressedFramer
	mediaPTS time.Duration

	// Data budget, set during Open and owned by the reader afterward. When
	// bounded, remaining counts down the declared WAV data-chunk bytes and the
	// stream ends when it reaches zero; an unbounded source streams until EOF.
	bounded   bool
	remaining int64

	// cancel aborts the streaming request. reqCtx is divorced from the caller's
	// context (context.WithoutCancel), so nothing else ever cancels it: storing
	// cancel here and calling it from initiateShutdown is the only way to
	// unblock a parked Body.Read on Close or a watchdog timeout.
	cancel context.CancelFunc

	// body and br are the response body and its buffered reader, owned by the
	// reader goroutine (and closed by its terminal sequence).
	body io.ReadCloser
	br   *bufio.Reader

	// openReadClassifier maps a raw read error hit while parsing the format header
	// during Open to the open-phase taxonomy: a stall that tripped the open
	// deadline or a caller cancellation surfaces as ErrRequestTimeout or the
	// caller error rather than a format error (issue #92). It is set once in Open
	// before the synchronous format probe and read only there, through the
	// classifyOpenRead method; it is nil outside an Open (and in a zero Client),
	// where the parsers report their own format error, preserving the pre-#92
	// malformed/short-stream behavior.
	openReadClassifier func(error) error

	// lastReadAt is the wall-clock time (UnixNano) of the last body read, for
	// Stats. Open stamps it once.
	lastReadAt atomic.Int64
	// idle is the watchdog clock: the reader restarts it on every read and
	// suspends it around OnFrame, and the watchdog derives its deadline from it.
	idle idle.Clock

	closeOnce sync.Once
	closing   chan struct{}
	done      chan struct{}
	// wg joins the watchdog goroutine, so Wait never returns while it is still
	// running.
	wg sync.WaitGroup

	// mu guards termErr.
	mu      sync.Mutex
	termErr error

	// Reader-owned PTS counter, in delivered sample-frames.
	samples uint64

	// Per-source receive counters: the reader writes, Stats reads.
	packets   atomic.Uint64
	payload   atomic.Uint64
	malformed atomic.Uint64

	// Reader-owned buffers, fixed arrays on the struct so the hot read/deliver
	// path allocates nothing. rbuf accumulates reads across a partial trailing
	// sample-frame; swapBuf holds the byte-swapped image of a big-endian frame.
	rbuf    [readBufSize]byte
	swapBuf [readBufSize]byte
}

// Client satisfies the root package's source-agnostic capture contract.
var _ audiostream.Source = (*Client)(nil)

// Open performs the whole HTTP handshake and returns an already-delivering
// source (os.Open semantics): it issues the GET, checks the status, resolves
// the audio format (parsing the WAV header when present), and spawns the reader
// before returning. From then on OnFrame is called on the reader goroutine.
//
// ctx bounds only the open phase. It is deliberately divorced from the
// streaming request (context.WithoutCancel), so cancelling ctx after Open
// returns does not end the stream; use Close for that. Config.Timeout bounds
// the open phase independently and classifies to ErrRequestTimeout.
//
// On failure it returns, with the connection torn down, one of: ErrInvalidURL
// (bad Config.URL), ctx.Err() (ctx cancelled during open), ErrRequestTimeout
// (open timed out), ErrConnectionClosed (other transport failure),
// *audiostream.RedirectError (a 3xx, matching audiostream.ErrRedirect),
// *StatusError (any other non-200, matching ErrBadStatus), ErrUnsupportedFormat
// (a media type or WAV shape this source will not decode), ErrFormatUnknown
// (raw audio whose rate and channels could not be resolved), ErrMalformedWAV
// (a broken WAV header), or ErrInsecureAuth (the server answered with a Basic
// challenge over plaintext http and Config.AllowInsecureAuth was not set).
//
//nolint:gocyclo,gocritic // The open handshake is a linear sequence of guarded steps; splitting it would scatter the shared teardown defer. Config is the documented public constructor signature, so hugeParam does not apply to a per-source entry point.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	cfg.applyDefaults()
	tgt, err := parseTarget(&cfg)
	if err != nil {
		return nil, err
	}
	// An already-cancelled caller context fails deterministically, without
	// depending on the AfterFunc winning a race against the dial below.
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}

	c := &Client{
		cfg:     cfg,
		url:     tgt.requestURL,
		closing: make(chan struct{}),
		done:    make(chan struct{}),
	}
	c.httpc = newHTTPClient(&cfg, &tgt)

	// reqCtx carries the caller's values but not its cancellation, so the
	// streaming request outlives ctx. cancel is stored for initiateShutdown.
	reqCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel

	// cancelOpen aborts the request during the open phase but becomes a no-op
	// once the open has finished and the reader owns the stream. Both the
	// caller-context bridge and the open timeout drive it, so a late timeout tick
	// racing the deferred timer.Stop cannot cancel a healthy, already-published
	// stream (whose first Body.Read would otherwise fail context.Canceled and
	// surface as a spurious ErrConnectionClosed).
	var openMu sync.Mutex
	openFinished := false
	cancelOpen := func() {
		openMu.Lock()
		defer openMu.Unlock()
		if openFinished {
			return
		}
		cancel()
	}

	// Tear down the half-open request on any failure path, and cancel on all of
	// them. On success ok flips and the reader owns the body instead.
	ok := false
	defer func() {
		if !ok {
			cancel()
			if c.body != nil {
				_ = c.body.Close()
			}
		}
	}()

	// Bridge a caller-context cancellation onto the request for the open phase
	// only; stop removes the hook when Open returns, so ctx never touches the
	// stream afterward. Deferred on every exit path per the leak fix.
	stop := context.AfterFunc(ctx, cancelOpen)
	defer stop()

	// A separate open-phase deadline, classified to ErrRequestTimeout. Deferred
	// Stop on every exit path so a failed Open never leaves the timer (and its
	// pinned cancel closure) armed.
	var timedOut atomic.Bool
	timer := time.AfterFunc(cfg.Timeout, func() {
		timedOut.Store(true)
		cancelOpen()
	})
	defer timer.Stop()

	// do issues an open-phase request and classifies a transport failure. The
	// challenge-response retry (authorize) shares it, so every attempt is bound
	// by the same open-phase timeout and caller-context cancellation.
	do := func(r *http.Request) (*http.Response, error) {
		resp, derr := c.httpc.Do(r) //nolint:bodyclose // On success the reader owns c.body and closes it in teardown; on failure the defer above (or authorize, for a superseded 401) closes it.
		if derr != nil {
			return nil, classifyOpenErr(ctx, derr, &timedOut)
		}
		return resp, nil
	}

	req, err := buildRequest(reqCtx, &cfg, &tgt)
	if err != nil {
		return nil, err
	}
	resp, err := do(req) //nolint:bodyclose // resp.Body transfers to the reader (c.body) on success or is closed by the deferred cleanup on failure; the challenge-response path closes any superseded 401.
	if err != nil {
		return nil, err
	}
	// A 401 with credentials on hand triggers the challenge-response exchange:
	// a Digest challenge is answered (over plaintext too, since Digest never
	// puts the password on the wire), a Basic challenge only where preemptive
	// Basic was already permitted. Without credentials the 401 falls through to
	// responseStatusError as a *StatusError, unchanged.
	if resp.StatusCode == http.StatusUnauthorized && (tgt.username != "" || tgt.password != "") {
		resp, err = c.authorize(reqCtx, do, resp, &cfg, &tgt) //nolint:bodyclose // authorize returns the response to proceed with (owned by the reader or closed by the deferred cleanup) and closes every 401 it supersedes.
		if err != nil {
			return nil, err
		}
	}
	c.body = resp.Body
	c.server = resp.Header.Get("Server")

	if serr := responseStatusError(resp); serr != nil {
		return nil, serr
	}
	c.br = bufio.NewReaderSize(bodyReader{resp.Body}, bodyBufSize)
	// Arm the open-phase read-error classifier before probing the format, so a
	// stall or a caller cancellation mid-header is reported through the
	// open-phase taxonomy rather than as a format error (issue #92).
	c.openReadClassifier = func(err error) error { return classifyHeaderReadErr(ctx, err, &timedOut) }
	ferr := c.resolveFormat(resp)
	// The synchronous format probe is done, so drop the open-phase classifier:
	// nothing invokes it afterward, and clearing it releases the caller ctx and
	// the timer flag the closure captured rather than pinning them for the life
	// of the stream.
	c.openReadClassifier = nil
	if ferr != nil {
		return nil, ferr
	}

	// The open has succeeded; neutralize the open-phase cancels before publishing
	// the stream, so a late timeout tick cannot abort a healthy reader.
	openMu.Lock()
	openFinished = true
	openMu.Unlock()

	// Start the watchdog clock before spawning the watchdog, so its first tick
	// measures from now rather than from the zero time.
	c.lastReadAt.Store(time.Now().UnixNano())
	c.idle.Start()
	if cfg.ReadIdle > 0 {
		c.wg.Add(1)
		go c.watchdog()
	}
	go c.reader()
	ok = true
	return c, nil
}

// newHTTPClient builds the private per-source HTTP client. It never follows
// redirects (CheckRedirect returns http.ErrUseLastResponse, so Do hands back
// the 3xx response for Open to surface as a *audiostream.RedirectError),
// disables transparent compression and keep-alives (a source is one request),
// and bounds the connect, TLS handshake, and response-header waits by
// Config.Timeout.
func newHTTPClient(cfg *Config, tgt *target) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: cfg.Timeout}).DialContext,
		TLSClientConfig:       tlsConfigFor(cfg, tgt),
		TLSHandshakeTimeout:   cfg.Timeout,
		ResponseHeaderTimeout: cfg.Timeout,
		DisableCompression:    true,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// tlsConfigFor returns the tls.Config for an https request: the caller's
// TLSConfig (cloned, with the server name filled in when empty and the minimum
// version raised to TLS 1.2 when unset), or a verified default keyed on the URL
// host. It mirrors the rtsp client's rule so both sources treat TLS the same.
func tlsConfigFor(cfg *Config, tgt *target) *tls.Config {
	if cfg.TLSConfig != nil {
		tc := cfg.TLSConfig.Clone()
		if tc.ServerName == "" {
			tc.ServerName = tgt.serverName
		}
		if tc.MinVersion == 0 {
			tc.MinVersion = tls.VersionTLS12
		}
		return tc
	}
	return &tls.Config{
		ServerName:         tgt.serverName,
		InsecureSkipVerify: cfg.InsecureTLS, //nolint:gosec // Opt-in via Config.InsecureTLS for self-signed endpoints, mirroring the rtsp client.
		MinVersion:         tls.VersionTLS12,
	}
}

// newRequest builds the bare GET (method, target URL, User-Agent) shared by the
// initial request and every challenge-response retry. It attaches no
// credentials; buildRequest adds preemptive Basic and the Digest retry sets its
// own Authorization.
func newRequest(ctx context.Context, cfg *Config, tgt *target) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tgt.requestURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidURL, err)
	}
	req.Header.Set("User-Agent", cfg.UserAgent)
	return req, nil
}

// buildRequest constructs the initial GET. It attaches preemptive Basic auth
// when a credential was resolved (URL userinfo or Config) AND the connection is
// safe to send it on: TLS, or Config.AllowInsecureAuth for plaintext http.
// Over plaintext without that opt-in it sends the request bare, so the password
// is never put on the wire before the server asks for it. The secure-by-default
// policy is then enforced at the challenge: a Digest challenge is answered
// regardless (Digest never sends the password in the clear), while a Basic
// challenge over unopted plaintext is refused with ErrInsecureAuth (see
// authorize). Attaching Basic over plaintext (opt-in) logs a warning; the URL
// is already credential-stripped.
func buildRequest(ctx context.Context, cfg *Config, tgt *target) (*http.Request, error) {
	req, err := newRequest(ctx, cfg, tgt)
	if err != nil {
		return nil, err
	}
	if tgt.username == "" && tgt.password == "" {
		return req, nil
	}
	if tgt.tls || cfg.AllowInsecureAuth {
		req.SetBasicAuth(tgt.username, tgt.password)
		if !tgt.tls && cfg.Logger != nil {
			cfg.Logger.Warn("httpsource: sending Basic credentials over a plaintext http connection", "url", tgt.requestURL)
		}
	}
	return req, nil
}

// responseStatusError maps the response status to the error Open should return,
// or nil for 200. A 3xx is a *audiostream.RedirectError (Do surfaced it because
// CheckRedirect refuses to follow); any other non-200 is a *StatusError.
func responseStatusError(resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return &audiostream.RedirectError{Location: resp.Header.Get("Location")}
	default:
		return &StatusError{Code: resp.StatusCode, Status: resp.Status}
	}
}

// classifyOpenErr maps a transport error from the open GET to a terminal cause:
// ErrRequestTimeout when the open-phase deadline fired or the transport
// reported a timeout, the caller's ctx.Err() when ctx cancelled the open, and
// ErrConnectionClosed (wrapping the cause) otherwise.
func classifyOpenErr(ctx context.Context, err error, timedOut *atomic.Bool) error {
	if timedOut.Load() {
		return fmt.Errorf("%w: %w", ErrRequestTimeout, err)
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return fmt.Errorf("%w: %w", ErrRequestTimeout, err)
	}
	return fmt.Errorf("%w: %w", ErrConnectionClosed, err)
}

// classifyHeaderReadErr classifies a raw read error hit while a format-header
// parser reads the body prefix during Open. It returns a non-nil open-phase
// error (ErrRequestTimeout when the open deadline fired or the transport timed
// out, the caller's ctx error when it cancelled, or ErrConnectionClosed for any
// other transport failure) when the read failed for a transient, retryable
// reason. It returns nil for a clean short read (io.EOF/io.ErrUnexpectedEOF) on
// an otherwise-quiet stream, i.e. a genuinely short but well-formed stream, so
// the parser reports it as its own format error (ErrMalformedWAV /
// ErrFormatUnknown). An open-phase timeout or a caller cancellation takes
// precedence over the read error's surface shape. A body that the server cut short
// is not a short read; see bodyReader.
func classifyHeaderReadErr(ctx context.Context, err error, timedOut *atomic.Bool) error {
	if !timedOut.Load() && ctx.Err() == nil && !errors.Is(err, errBodyCut) &&
		(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		return nil
	}
	return classifyOpenErr(ctx, err, timedOut)
}

// errBodyCut is the read error of a body that ends before its Content-Length or before
// its chunked transfer coding does.
var errBodyCut = fmt.Errorf("httpsource: response body cut short: %w", io.ErrUnexpectedEOF)

// bodyReader reads a response body. For a cut one net/http returns a plain
// io.ErrUnexpectedEOF, which io.ReadFull and the WAV readers also make out of a clean
// end. bodyReader returns errBodyCut instead, so that classifyHeaderReadErr can tell.
// With neither of the two, a server that closes the connection early ends the body
// cleanly.
type bodyReader struct{ io.Reader }

func (r bodyReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = errBodyCut
	}
	return n, err
}

// classifyOpenRead applies the open-phase read-error classifier armed for the
// current Open, if any. It returns a non-nil open-phase error (ErrRequestTimeout,
// the caller ctx error, or ErrConnectionClosed) when a header-parse read failed
// for a transient, retryable reason, and nil when the caller should report its
// own format error: when err is nil, outside an Open (a zero Client, where
// openReadClassifier is unset), or for a clean short read. Centralizing the two
// nil guards keeps the parser call sites to a single line.
func (c *Client) classifyOpenRead(err error) error {
	if err == nil || c.openReadClassifier == nil {
		return nil
	}
	return c.openReadClassifier(err)
}

// isCompressed reports whether the source is a compressed codec (MP3 or AAC),
// framed through c.framer rather than delivered as fixed-width PCM. resolveFormat
// sets c.codec and c.framer together (setupMP3, setupAAC), so either signals it;
// this helper names the predicate the reader and Format both test.
func (c *Client) isCompressed() bool { return c.framer != nil }

// Format returns the source's audio format descriptor. A compressed source
// (MP3 or AAC) reports its codec with Kind KindCompressed and, per the AudioFormat
// contract, SampleRate and Channels 0: the true geometry is the consumer's
// decoder's to determine (each delivered frame's header also carries it). A PCM
// source (WAV or raw/L16) reports KindPCMS16LE at the resolved sample rate and
// channel count; those frames are always little-endian s16le regardless of the
// source byte order, so SampleRate and Channels are populated. It is immutable
// after Open and safe from any goroutine, including from inside OnFrame.
func (c *Client) Format() audiostream.AudioFormat {
	if c.isCompressed() {
		return audiostream.AudioFormat{
			Codec: c.codec,
			Kind:  audiostream.PayloadKindFor(c.codec),
		}
	}
	codec := audiostream.CodecL16{ClockRate: c.rate, Channels: c.channels}
	return audiostream.AudioFormat{
		Codec:      codec,
		Kind:       audiostream.PayloadKindFor(codec),
		SampleRate: c.rate,
		Channels:   c.channels,
	}
}

// Wait blocks until the stream ends and returns the terminal cause: ErrStreamEnded
// on an orderly end, audiostream.ErrClosed after Close, ctx.Err() if ctx
// cancels first, audiostream.ErrReadTimeout on watchdog expiry,
// ErrConnectionClosed (wrapping the cause) on connection loss, or
// audiostream.ErrCallbackExit when OnFrame called runtime.Goexit. The first cause
// wins. After Wait returns, OnFrame will not be called again. Do not call Wait
// from inside OnFrame; it deadlocks.
func (c *Client) Wait(ctx context.Context) error {
	select {
	case <-c.done:
		return c.termError()
	case <-ctx.Done():
		c.initiateShutdown(ctx.Err())
		<-c.done
		return c.termError()
	}
}

// Close ends the stream. It is idempotent and safe from any goroutine,
// including from inside OnFrame. It cancels the streaming request, which
// unblocks the reader; Wait afterwards returns audiostream.ErrClosed unless an
// earlier cause had already ended the stream. Close returns nil.
func (c *Client) Close() error {
	c.initiateShutdown(audiostream.ErrClosed)
	return nil
}

// Stats returns a snapshot of the source's receive counters in a freshly
// allocated map keyed by the single track ID 0. PayloadBytes is the delivered
// payload (PCM bytes for a PCM source, coded-frame bytes for a compressed one)
// and Malformed counts data that could not be delivered as a whole frame: a
// dropped partial sample-frame on the PCM path, or a resync discard (leading
// garbage, a false sync, or a truncated final frame) on the compressed path.
// LastFrameAt is the last read time and Stats.CapturedAt the snapshot time.
// WireBytes stays zero, since this source does not meter transport framing
// apart from the payload, as do the other counters it has no equivalent for.
// Safe from any goroutine, including from inside OnFrame.
func (c *Client) Stats() audiostream.Stats {
	ts := audiostream.TrackStats{
		Packets:      c.packets.Load(),
		PayloadBytes: c.payload.Load(),
		Malformed:    c.malformed.Load(),
	}
	// lastReadAt is stamped at Open and on every read, so it is non-zero for the
	// life of the source and maps directly to the media-liveness clock.
	if nanos := c.lastReadAt.Load(); nanos != 0 {
		ts.LastFrameAt = time.Unix(0, nanos)
	}
	// Stamp CapturedAt after loading every counter, so a read landing mid-snapshot
	// cannot make LastFrameAt outrank it and yield a negative age when a consumer
	// computes CapturedAt.Sub(LastFrameAt). It also carries a monotonic reading
	// for snapshot-to-snapshot elapsed time.
	capturedAt := time.Now()
	return audiostream.Stats{
		CapturedAt: capturedAt,
		Tracks:     map[int]audiostream.TrackStats{0: ts},
	}
}

// Info returns the source-neutral identity snapshot: the request URL with
// credentials stripped, and the response Server header ("" when the server sent
// none). Safe from any goroutine, including from inside OnFrame.
func (c *Client) Info() audiostream.SourceInfo {
	return audiostream.SourceInfo{URL: c.url, Server: c.server}
}

// initiateShutdown funnels every terminal trigger through one place, exactly
// once; the first cause wins. It records the cause, signals the watchdog and
// reader by closing closing, and cancels the streaming request to unblock a
// parked Body.Read.
func (c *Client) initiateShutdown(cause error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		if c.termErr == nil {
			c.termErr = cause
		}
		c.mu.Unlock()
		close(c.closing)
		if c.cancel != nil {
			c.cancel()
		}
	})
}

// termError returns the recorded terminal cause, or nil if none yet.
func (c *Client) termError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.termErr
}

// reader is the single reader goroutine. It owns every read of the response
// body for the source's life. A deferred recover funnels a panic raised inside
// the loop (an OnFrame callback, above all) into shutdown, so such a panic
// becomes a clean stream end rather than a process crash. When the loop ends it
// performs the terminal teardown and, as its final act, closes done.
func (c *Client) reader() {
	defer close(c.done)
	defer c.teardown()
	// Unconditional, because recover cannot see runtime.Goexit. Every other end has
	// recorded its cause by then, and the first cause wins.
	defer c.initiateShutdown(audiostream.ErrCallbackExit)
	defer c.recoverReader()
	c.readLoop()
}

// recoverReader turns a panic in the reader into a fatal shutdown cause.
func (c *Client) recoverReader() {
	if r := recover(); r != nil {
		c.initiateShutdown(fmt.Errorf("httpsource: reader panic: %v", r))
	}
}

// readLoop drives delivery for the source's life. A compressed source (MP3 or
// AAC) is delegated to readCompressed, which frames the body into coded frames.
// Otherwise it runs the PCM path: accumulate body bytes into rbuf and deliver
// each whole sample-frame prefix, carrying the sub-frame remainder across reads
// so a frame split by a read boundary is never delivered half. It runs until a
// terminal condition, whose shutdown it funnels before returning.
func (c *Client) readLoop() {
	if c.isCompressed() {
		c.readCompressed()
		return
	}
	fill := 0
	for {
		select {
		case <-c.closing:
			return
		default:
		}
		if c.bounded && c.remaining == 0 {
			// The declared data chunk is fully consumed. Any sub-frame tail is a
			// truncated final frame; count it and drop it, as deliverL16 does.
			c.dropPartial(fill)
			c.initiateShutdown(ErrStreamEnded)
			return
		}
		limit := len(c.rbuf) - fill
		if c.bounded && int64(limit) > c.remaining {
			limit = int(c.remaining)
		}
		n, err := c.br.Read(c.rbuf[fill : fill+limit])
		if n > 0 {
			fill = c.absorb(fill, n)
		}
		if err != nil {
			cause := c.classifyReadErr(err)
			// An orderly end with an undelivered sub-frame tail drops and counts
			// it. A connection loss or a local Close does not: the tail is lost
			// data, not a malformed frame.
			if errors.Is(cause, ErrStreamEnded) {
				c.dropPartial(fill)
			}
			c.initiateShutdown(cause)
			return
		}
	}
}

// stampRead records a body read that returned data, for Stats and the watchdog.
func (c *Client) stampRead(now time.Time) {
	c.lastReadAt.Store(now.UnixNano())
	c.idle.Waiting()
}

// absorb stamps the read, charges it against a bounded budget, delivers the
// whole-frame prefix of the accumulated bytes, compacts the sub-frame remainder
// to the front of rbuf, and returns the new fill.
func (c *Client) absorb(fill, n int) int {
	now := time.Now()
	c.stampRead(now)
	if c.bounded {
		c.remaining -= int64(n)
	}
	usable := fill + n
	deliver := usable - usable%c.frameBytes
	if deliver > 0 {
		c.deliverFrame(c.rbuf[:deliver], now)
	}
	rem := usable - deliver
	if rem > 0 {
		copy(c.rbuf[:rem], c.rbuf[deliver:usable])
	}
	return rem
}

// deliverFrame counts one PCM delivery and, when OnFrame is set, hands it over.
// A little-endian source (WAV or raw LE) is delivered zero-copy; a big-endian
// source is byte-swapped into swapBuf first. The frame's PTS is the presentation
// time of its first sample, computed from the running sample-frame count before
// this delivery advances it, so the first frame is at PTS 0 and successive PTSs
// are strictly increasing. pcm is a whole number of sample-frames.
//
// A PCM source has one fixed sample rate, so PTS comes from the cumulative
// sample count through the shared overflow-safe mediatime helper. With no
// callback the byte swap, PTS, and counter advance are all wasted work (nothing
// reads the PTS), so the nil path only counts the delivery.
func (c *Client) deliverFrame(pcm []byte, now time.Time) {
	if c.cfg.OnFrame == nil {
		c.emitFrame(pcm, 0, now)
		return
	}
	out := pcm
	if c.swap {
		out = c.byteSwap(pcm)
	}
	c.emitFrame(out, mediatime.PTSFromSamples(c.samples, c.rate), now)
	c.samples += uint64(len(pcm) / c.frameBytes)
}

// emitFrame counts one delivered frame and, when OnFrame is set, hands it over
// with the source's fixed fields (track 0, no RTP time, no sequence gap). It is
// the shared tail of the PCM path (deliverFrame) and the compressed path
// (deliverCompressed): both count every frame whether or not a callback consumes
// it, so the count is unconditional and only the callback is guarded. data
// aliases reader-owned memory and is valid only during the callback. The caller
// owns byte swap, PTS, and the clock advance; emitFrame does none of them (the
// PCM path advances its sample counter after this returns, the compressed path
// advances its media clock before, so no ordering is assumed here).
func (c *Client) emitFrame(data []byte, pts time.Duration, now time.Time) {
	c.packets.Add(1)
	c.payload.Add(uint64(len(data)))
	if c.cfg.OnFrame == nil {
		return
	}
	// The watchdog runs on its own goroutine, so without this it would take a
	// callback longer than ReadIdle for a silent peer.
	c.idle.Handling()
	c.cfg.OnFrame(audiostream.Frame{
		TrackID:    0,
		Data:       data,
		RTPTime:    0,
		PTS:        pts,
		ReceivedAt: now,
		SeqGap:     0,
	})
	c.idle.Waiting()
}

// byteSwap writes the little-endian image of a big-endian s16 buffer into
// swapBuf and returns the written prefix. The manual pairwise loop is the same
// shape the rtsp L16 path uses: a benchmark there found encoding/binary about
// 40% slower on this per-frame path, and the manual form is equally
// alloc-free. len(pcm) is even (a whole number of 2-byte samples) and never
// exceeds len(swapBuf).
func (c *Client) byteSwap(pcm []byte) []byte {
	n := len(pcm)
	dst := c.swapBuf[:n]
	for i := 0; i+1 < n; i += 2 {
		dst[i] = pcm[i+1]
		dst[i+1] = pcm[i]
	}
	return dst
}

// dropPartial counts an undelivered sub-frame tail as malformed, mirroring the
// rtsp L16 whole-frame rule so a consumer concatenating frames never sees a
// half-frame that shifts channel interleaving.
func (c *Client) dropPartial(fill int) {
	if fill > 0 {
		c.malformed.Add(1)
	}
}

// classifyReadErr maps a body read error to the terminal cause: the recorded
// cause when shutdown is already in progress (a Close or watchdog interrupt we
// induced), ErrStreamEnded on a clean EOF, and ErrConnectionClosed (wrapping the
// cause) otherwise. It checks the shutdown state first, so the cancellation this
// source itself triggered surfaces as the first recorded cause rather than as a
// spurious connection error.
func (c *Client) classifyReadErr(err error) error {
	select {
	case <-c.closing:
		if te := c.termError(); te != nil {
			return te
		}
	default:
	}
	if errors.Is(err, io.EOF) {
		return ErrStreamEnded
	}
	return fmt.Errorf("%w: %w", ErrConnectionClosed, err)
}

// teardown is the reader's terminal sequence: close the body (unblocking
// nothing, since the reader is the only reader, but releasing the connection)
// and join the watchdog goroutine. It runs after the loop has funneled its
// cause, so closing is already closed and the watchdog will observe it.
func (c *Client) teardown() {
	if c.body != nil {
		_ = c.body.Close()
	}
	c.wg.Wait()
}

// watchdog ends the stream with audiostream.ErrReadTimeout when no body byte
// arrives within Config.ReadIdle of waiting for one. It exits on closing.
func (c *Client) watchdog() {
	defer c.wg.Done()
	if c.idle.Expired(c.cfg.ReadIdle, c.closing) {
		c.initiateShutdown(audiostream.ErrReadTimeout)
	}
}
