package hlssource

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	audiostream "github.com/tphakala/go-audio-stream"
)

// Repeated segment paths, factored to satisfy goconst.
const (
	segURL  = "/s.ts"
	segURL0 = "/s0.ts"
	segURL1 = "/s1.ts"
	segURL2 = "/s2.ts"
	segRel0 = "s0.ts"
	segRel1 = "s1.ts"
	segRel2 = "s2.ts"

	// tsSegURL0 and tsSegRel0 name a second MPEG-TS segment path, distinct from
	// segURL0 so a fixture map can hold both without collision.
	tsSegURL0 = "/seg0.ts"
	tsSegRel0 = "seg0.ts"
)

// fastReload shrinks the live-reload cadence for deterministic tests and returns
// a cleanup that restores the production cadence.
func fastReload(t *testing.T) {
	t.Helper()
	prev := reloadDelayFor
	reloadDelayFor = func(_ time.Duration, _ bool) time.Duration { return 5 * time.Millisecond }
	t.Cleanup(func() { reloadDelayFor = prev })
}

// hlsServer is an in-process HLS origin. It serves segments from a fixed map and
// a playlist from a function of the reload count, so a live test can evolve it.
type hlsServer struct {
	mu       sync.Mutex
	segments map[string][]byte
	playlist func(reloadN int) (body string, status int)
	reloads  int
	// requests counts every request by path, so a test can assert how many times
	// a given segment or initialization segment was actually fetched. A count is
	// the only way to observe work the client repeats needlessly, since a
	// redundant re-fetch is invisible in the delivered frames.
	requests map[string]int
}

// requestCount reports how many times path has been requested.
func (h *hlsServer) requestCount(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requests[path]
}

func (h *hlsServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func (h *hlsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	if h.requests == nil {
		h.requests = make(map[string]int)
	}
	h.requests[r.URL.Path]++
	h.mu.Unlock()
	if body, ok := h.segment(r.URL.Path); ok {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(body)
		return
	}
	h.mu.Lock()
	h.reloads++
	n := h.reloads
	fn := h.playlist
	h.mu.Unlock()
	body, status := fn(n)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func (h *hlsServer) segment(path string) ([]byte, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, ok := h.segments[path]
	return b, ok
}

// collector accumulates delivered frames for assertions after Wait.
type collector struct {
	mu     sync.Mutex
	frames []audiostream.Frame
	datas  [][]byte
}

//nolint:gocritic // OnFrame is func(audiostream.Frame); the value parameter is required by that signature.
func (c *collector) onFrame(f audiostream.Frame) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.datas = append(c.datas, bytes.Clone(f.Data))
	c.frames = append(c.frames, f)
}

func (c *collector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.frames)
}

// vodServer builds a server hosting a VOD playlist referencing segs (path ->
// TS bytes) in order with an ENDLIST.
func vodServer(t *testing.T, order []string, segs map[string][]byte) *httptest.Server {
	t.Helper()
	specs := make([]segSpec, len(order))
	for i, p := range order {
		specs[i] = segSpec{uri: p[1:], duration: 1.0} // strip leading "/" for a relative URI
	}
	body := buildMediaPlaylist(1, 0, true, specs)
	h := &hlsServer{
		segments: segs,
		playlist: func(int) (string, int) { return body, http.StatusOK },
	}
	return h.start(t)
}

func TestOpenResolvesASC(t *testing.T) {
	stream, _ := adtsStream(3, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	srv := vodServer(t, []string{tsSegURL0}, map[string][]byte{tsSegURL0: seg})
	c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close() }()
	f := c.Format()
	aac, ok := f.Codec.(audiostream.CodecAAC)
	if !ok {
		t.Fatalf("codec = %T, want CodecAAC", f.Codec)
	}
	if !bytes.Equal(aac.AudioSpecificConfig, wantASC) {
		t.Errorf("ASC = %x, want %x", aac.AudioSpecificConfig, wantASC)
	}
	if f.Kind != audiostream.KindCompressed || f.SampleRate != 0 || f.Channels != 0 {
		t.Errorf("format = %+v, want KindCompressed with zero rate/channels", f)
	}
}

// A false header can claim more than the first segment holds. Open then flushes the
// segment, and delivery goes on with the next one, also when that has no PAT and a PMT
// damaged so that it reads MP3. One can also end just where a transport packet is
// missing. Its frame is delivered then, but does not give the configuration, because a
// header confirms the frames behind it. Without any confirmed frame the first one counts.
func TestOpenPastFalseHeader(t *testing.T) {
	first, aus := adtsStream(5, 60)
	second, more := adtsStream(5, 70)
	long := adtsHeader(8000)
	fake, fakeAU := falseFrame()
	apart := slices.Concat(buildPAT(0x1000), buildPMT(0x1000, 0x0100, streamTypeAAC),
		lonePackets(first[:67], first[67:134], fake, first[134:201]))
	// The last frame before a change is lost, because the header behind it differs.
	other, changed := adtsStream(3, 90)
	for i := range 3 {
		other[97*i+2] = fxProfile<<6 | 3<<2 // 48000 Hz
	}
	for _, tc := range []struct {
		name      string
		seg       []byte
		want      [][]byte
		malformed uint64
	}{
		{"longer than the segment", buildTSSegment(slices.Concat(long, first), 0x1000, 0x0100), aus, 1},
		{"longer than the segment, with two frames", buildTSSegment(slices.Concat(long, first[:134]), 0x1000, 0x0100), aus[:2], 1},
		{"ends at a break", slices.Concat(buildPAT(0x1000), buildPMT(0x1000, 0x0100, streamTypeAAC),
			lonePackets(fake, first[:67]), tsPESPackets(0x0100, buildPES(first[67:]))), slices.Concat([][]byte{fakeAU}, aus), 2},
		{"ends at a break behind frames that stand alone", apart, [][]byte{aus[0], aus[1], fakeAU, aus[2]}, 3},
		{"none, but the configuration changes later on", buildTSSegment(slices.Concat(first, other), 0x1000, 0x0100), slices.Concat(aus[:4], changed), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := vodServer(t, []string{segURL0, segURL1}, map[string][]byte{
				segURL0: tc.seg,
				segURL1: append(buildPMT(0x1000, 0x0100, streamTypeMP3a), tsPESPackets(0x0100, buildPES(second))...),
			})
			wantDelivered(t, srv.URL, slices.Concat(tc.want, more), tc.malformed)
		})
	}
}

// falseFrame builds a frame for 48000 Hz, and its access unit.
func falseFrame() (frame, au []byte) {
	frame, au = adtsFrame(0x55, 90)
	frame[2] = fxProfile<<6 | 3<<2
	return frame, au
}

// lonePackets puts each frame into a packet of its own, with packets missing in between.
func lonePackets(frames ...[]byte) []byte {
	out := make([]byte, 0, len(frames)*tsPacketLen)
	for i, frame := range frames {
		cc := uint8(5 * (i + 1))
		out = append(out, tsPacket(0x0100, true, &cc, buildPES(frame))...)
	}
	return out
}

// A lost segment does not change the mux: the tables from before it hold for a segment
// that brings none. The first PMT after it replaces the old one, whatever it holds. A
// marked discontinuity drops the tables, once.
func TestTablesAfterLoss(t *testing.T) {
	fastReload(t)
	es0, before := adtsStream(3, 40)
	es1, after := adtsStream(3, 50)
	both := slices.Concat(before, after)
	nextPAT, nextPMT := buildPATSection(0x1001), buildPMTSection(0x0100, 0x1B, 0)
	nextPAT[5] &^= 1 // current_next_indicator
	nextPMT[5] &^= 1
	longPMT := func(pid uint16, streamType byte) []byte {
		return psiPackets(pid, buildPMTSection(0x0100, streamType, 300))
	}
	// The start of a frame on the old audio PID, whose end would be that of the first frame
	// of es1, comes ahead of the tables. The counter of es1 begins at 0.
	start := func(cc uint8) []byte {
		return tsPacket(0x0100, true, &cc, buildPES(append(adtsHeader(20+57), make([]byte, 13)...)))
	}
	audio := tsPESPackets(0x0100, buildPES(es1))
	segs := map[string][]byte{
		"/first.ts":   buildTSSegment(es0, 0x1000, 0x0100),
		"/bare.ts":    audio,
		"/tables.ts":  buildTSSegment(es1, 0x1000, 0x0100),
		"/moved.ts":   buildTSSegment(es1, 0x1001, 0x0101),
		"/mp3.ts":     buildTSSegmentType(es1, 0x1000, 0x0100, streamTypeMP3a),
		"/video.ts":   buildTSSegmentType(es1, 0x1000, 0x0100, 0x1B),
		"/nextpmt.ts": slices.Concat(psiPackets(0x1000, nextPMT), audio),
		"/nextpat.ts": slices.Concat(psiPackets(patPID, nextPAT), buildPMT(0x1000, 0x0101, streamTypeAAC),
			tsPESPackets(0x0101, buildPES(es1))),
		// The counter begins again at 0 with each PES, which is a break.
		"/break.ts": slices.Concat(audio, audio,
			buildPMT(0x1000, 0x0100, streamTypeMP3a), audio),
		"/repeated.ts":  append(start(0), buildTSSegment(es1, 0x1001, 0x0101)...),
		"/continued.ts": append(start(15), buildTSSegment(es1, 0x1001, 0x0101)...),
		"/off.ts":       slices.Concat(start(0), buildPAT(0x1000), buildPMT(0x1000, 0x0100, 0x1B)),
		"/split.ts": slices.Concat(audio[:tsPacketLen], buildPAT(0x1000), buildPMT(0x1000, 0x0100, streamTypeAAC),
			audio[tsPacketLen:]),
		// A PMT of two packets, of which the second one is lost, and the end of another one.
		"/cut.ts":     slices.Concat(audio, longPMT(0x1000, streamTypeAAC)[:tsPacketLen]),
		"/tail.ts":    append(longPMT(0x1000, streamTypeMP3a)[tsPacketLen:], audio...),
		"/pattail.ts": slices.Concat(buildPAT(0x1000), longPMT(0x1000, streamTypeMP3a)[tsPacketLen:], audio),
		// The PAT names another PID between the two packets of a PMT. What follows there is
		// the end of a PMT too, but not of that one.
		"/repat.ts": slices.Concat(longPMT(0x1000, streamTypeMP3a)[:tsPacketLen], buildPAT(0x1001),
			longPMT(0x1001, streamTypeMP3a)[tsPacketLen:], audio),
		// The same PAT again changes nothing.
		"/samepat.ts": slices.Concat(longPMT(0x1000, streamTypeMP3a)[:tsPacketLen], buildPAT(0x1000),
			longPMT(0x1000, streamTypeMP3a)[tsPacketLen:], audio),
		"/splice.ts": slices.Concat(tsAudioPacketsCC(0x0100, buildPES(es1), -1, 0),
			buildPMT(0x1000, 0x0100, streamTypeMP3a), audio),
		"/tomp3.ts": slices.Concat(buildPAT(0x1001), buildPMT(0x1001, 0x0100, streamTypeMP3a),
			tsPESPackets(0x0100, buildPES(bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, 200)))),
		"/around.ts": slices.Concat(buildPMT(0x1000, 0x0100, streamTypeMP3a), buildPMT(0x1000, 0x0100, streamTypeAAC),
			buildPMT(0x1000, 0x0100, streamTypeMP3a), audio),
		"/onlyvideo.ts": slices.Concat(buildPAT(0x1000), buildPMT(0x1000, 0x0100, 0x1B)),
		"/onlymp3.ts":   slices.Concat(buildPAT(0x1000), buildPMT(0x1000, 0x0100, streamTypeMP3a)),
	}
	seg := func(name string) segSpec { return segSpec{uri: name + ".ts", duration: 1} }
	gap, bare := seg("gap"), seg("bare")
	gap.gap = true
	markedGap, markedTables, markedTail := gap, seg("tables"), seg("pattail")
	markedGap.discontinuity, markedTables.discontinuity, markedTail.discontinuity = true, true, true
	for _, tc := range []struct {
		name string
		seq  uint64 // of the first segment after the reload; 1 follows the first segment
		segs []segSpec
		want [][]byte
		err  error
	}{
		{"gap", 1, []segSpec{gap, bare}, both, ErrStreamEnded},
		{"lost window", 5, []segSpec{bare}, both, ErrStreamEnded},
		{"discontinuity on a gap segment", 1, []segSpec{markedGap, gap, bare}, before, ErrStreamEnded},
		{"discontinuity one segment ago", 1, []segSpec{markedTables, bare}, slices.Concat(both, after), ErrStreamEnded},
		{"new PIDs", 1, []segSpec{gap, seg("moved")}, both, ErrStreamEnded},
		{"new PIDs behind old audio, same counter", 1, []segSpec{gap, seg("repeated")}, both, ErrStreamEnded},
		{"new PIDs behind old audio, next counter", 1, []segSpec{gap, seg("continued")}, both, ErrStreamEnded},
		{"same PIDs behind audio", 1, []segSpec{gap, seg("split")}, both, ErrStreamEnded},
		{"no audio behind old audio, then the old PID again", 1, []segSpec{gap, seg("off"), seg("tables")}, both, ErrStreamEnded},
		{"PMT with video only", 1, []segSpec{gap, seg("video")}, before, ErrStreamEnded},
		{"PMT with MP3 only", 1, []segSpec{gap, seg("mp3")}, before, ErrUnsupportedCodec},
		{"PMT with MP3 only, nothing lost", 1, []segSpec{seg("mp3")}, both, ErrStreamEnded},
		{"PMT with MP3 only, twice, no AAC", 1, []segSpec{seg("tomp3"), seg("tomp3")}, before, ErrUnsupportedCodec},
		{"PMT with MP3 only, twice, AAC goes on", 1, []segSpec{seg("mp3"), seg("mp3")}, slices.Concat(both, after), ErrStreamEnded},
		{"PMT with MP3 only, twice, around a good one", 1, []segSpec{seg("around")}, both, ErrStreamEnded},
		{"PMT with MP3 only, twice, each behind one with video only", 1,
			[]segSpec{seg("onlyvideo"), seg("onlymp3"), seg("onlyvideo"), seg("onlymp3"), bare}, both, ErrStreamEnded},
		{"PMT with MP3 only, second one after a gap", 1, []segSpec{gap, seg("tables"), seg("mp3")}, slices.Concat(both, after), ErrStreamEnded},
		{"PMT with MP3 only, behind a break", 1, []segSpec{seg("break")}, slices.Concat(both, after, after), ErrStreamEnded},
		{"PMT with MP3 only, behind a marked splice", 1, []segSpec{seg("splice")}, slices.Concat(both, after), ErrStreamEnded},
		{"PMT cut by a gap", 1, []segSpec{seg("cut"), gap, seg("tail")}, slices.Concat(both, after), ErrStreamEnded},
		{"PMT cut by a discontinuity", 1, []segSpec{seg("cut"), markedTail}, both, ErrStreamEnded},
		{"PMT cut by a PAT that moves it", 1, []segSpec{gap, seg("repat")}, both, ErrStreamEnded},
		{"PMT around the same PAT again", 1, []segSpec{gap, seg("samepat")}, before, ErrUnsupportedCodec},
		{"PMT not in force yet", 1, []segSpec{gap, seg("nextpmt")}, both, ErrStreamEnded},
		{"PAT not in force yet", 1, []segSpec{seg("nextpat")}, both, ErrStreamEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &hlsServer{segments: segs, playlist: func(n int) (string, int) {
				if n == 1 {
					return buildMediaPlaylist(1, 0, false, []segSpec{{uri: "first.ts", duration: 1}}), http.StatusOK
				}
				return buildMediaPlaylist(1, tc.seq, true, tc.segs), http.StatusOK
			}}
			col := &collector{}
			c, err := Open(t.Context(), Config{URL: h.start(t).URL + "/live.m3u8", OnFrame: col.onFrame})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := c.Wait(t.Context()); !errors.Is(err, tc.err) {
				t.Errorf("Wait = %v, want %v", err, tc.err)
			}
			if !slices.EqualFunc(col.datas, tc.want, bytes.Equal) {
				t.Errorf("delivered %d access units that differ from the %d expected", len(col.datas), len(tc.want))
			}
		})
	}
}

// The first segment is not flushed when it gives the format, so a frame that goes on in
// the next one is delivered whole.
func TestOpenKeepsFrameSplitAfterFirstSegment(t *testing.T) {
	stream, aus := adtsStream(10, 60)
	cut := len(stream)/2 + 20
	wantDelivered(t, vodServer(t, []string{segURL0, segURL1}, map[string][]byte{
		segURL0: buildTSSegment(stream[:cut], 0x1000, 0x0100),
		segURL1: buildTSSegment(stream[cut:], 0x1000, 0x0100),
	}).URL, aus, 0)
}

// After Open the frames of another configuration are delivered too, also when a break
// follows each of them.
func TestLoneFramesOfNewConfiguration(t *testing.T) {
	first, aus := adtsStream(5, 60)
	fake, fakeAU := falseFrame()
	wantDelivered(t, vodServer(t, []string{segURL0, segURL1}, map[string][]byte{
		segURL0: buildTSSegment(first, 0x1000, 0x0100),
		segURL1: lonePackets(fake, fake, fake),
	}).URL, slices.Concat(aus, [][]byte{fakeAU, fakeAU, fakeAU}), 2)
}

// wantDelivered plays the VOD playlist at url to its end and checks the configuration, the
// access units and the malformed count.
func wantDelivered(t *testing.T, url string, want [][]byte, malformed uint64) {
	t.Helper()
	col := &collector{}
	c, err := Open(t.Context(), Config{URL: url + "/vod.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	if !slices.EqualFunc(col.datas, want, bytes.Equal) {
		t.Errorf("delivered %d access units that differ from the %d sent", len(col.datas), len(want))
	}
	if aac, ok := c.Format().Codec.(audiostream.CodecAAC); !ok || !bytes.Equal(aac.AudioSpecificConfig, wantASC) {
		t.Errorf("Codec = %+v, want the AudioSpecificConfig %x", c.Format().Codec, wantASC)
	}
	if got := c.Stats().Tracks[0].Malformed; got != malformed {
		t.Errorf("Malformed = %d, want %d", got, malformed)
	}
}

// A first segment gives no format without a whole frame, or with a single one that no
// header confirms.
func TestOpenFailsOnOneUnconfirmedFrame(t *testing.T) {
	frames, _ := adtsStream(5, 60)
	for _, tc := range []struct {
		name string
		adts []byte
	}{
		{"no whole frame", append(adtsHeader(8000), 1, 2, 3)},
		{"false header that fits", append(adtsHeader(7+len(frames)), frames...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := vodServer(t, []string{segURL0}, map[string][]byte{segURL0: buildTSSegment(tc.adts, 0x1000, 0x0100)})
			c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8"})
			if err == nil {
				_ = c.Close()
			}
			if !errors.Is(err, ErrMalformedSegment) {
				t.Fatalf("Open = %v, want ErrMalformedSegment", err)
			}
		})
	}
}

func TestVODDeliversAllSegmentsThenEnds(t *testing.T) {
	var wantAUs [][]byte
	segs := map[string][]byte{}
	order := []string{segURL0, segURL1, segURL2}
	for i, p := range order {
		stream, aus := adtsStream(2, 40+i) // distinct payload lengths per segment
		segs[p] = buildTSSegment(stream, 0x1000, 0x0100)
		wantAUs = append(wantAUs, aus...)
	}
	srv := vodServer(t, order, segs)
	col := &collector{}
	start := time.Now()
	c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	if col.count() != len(wantAUs) {
		t.Fatalf("delivered %d AUs, want %d", col.count(), len(wantAUs))
	}
	// Every segment, also the first one, which Open demuxes, was read in between.
	for i, f := range col.frames {
		if f.ReceivedAt.Before(start) || f.ReceivedAt.After(time.Now()) {
			t.Errorf("frame %d ReceivedAt = %v, want a time since %v", i, f.ReceivedAt, start)
		}
	}
	// Byte identity end to end: the delivered AUs equal the fixture's, in order,
	// across the pending-first-segment and streamed-remainder boundary.
	for i := range wantAUs {
		if !bytes.Equal(col.datas[i], wantAUs[i]) {
			t.Errorf("AU %d bytes mismatch end to end", i)
		}
	}
	// PTS strictly increasing from 0.
	var prev time.Duration = -1
	for i, f := range col.frames {
		if f.PTS <= prev && i > 0 {
			t.Errorf("frame %d PTS %v not increasing (prev %v)", i, f.PTS, prev)
		}
		prev = f.PTS
	}
	if col.frames[0].PTS != 0 {
		t.Errorf("first PTS = %v, want 0", col.frames[0].PTS)
	}
	st := c.Stats().Tracks[0]
	if st.Packets != uint64(len(wantAUs)) {
		t.Errorf("Stats packets = %d, want %d", st.Packets, len(wantAUs))
	}
}

func TestMasterSelectsMediaPlaylist(t *testing.T) {
	stream, aus := adtsStream(2, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	mediaBody := buildMediaPlaylist(1, 0, true, []segSpec{{uri: "seg.ts", duration: 1.0}})
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000\nmedia.m3u8\n"
	h := &hlsServer{
		segments: map[string][]byte{"/seg.ts": seg},
		playlist: func(n int) (string, int) {
			// First request is the master, subsequent are the media playlist.
			if n == 1 {
				return master, http.StatusOK
			}
			return mediaBody, http.StatusOK
		},
	}
	srv := h.start(t)
	col := &collector{}
	c, err := Open(t.Context(), Config{URL: srv.URL + "/master.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	if col.count() != len(aus) {
		t.Errorf("delivered %d AUs via master, want %d", col.count(), len(aus))
	}
}

func TestLiveReloadDeliversNewSegments(t *testing.T) {
	fastReload(t)
	s0, au0 := adtsStream(2, 40)
	s1, au1 := adtsStream(2, 45)
	segs := map[string][]byte{
		segURL0: buildTSSegment(s0, 0x1000, 0x0100),
		segURL1: buildTSSegment(s1, 0x1000, 0x0100),
	}
	v1 := buildMediaPlaylist(1, 0, false, []segSpec{{uri: segRel0, duration: 1.0}})
	v2 := buildMediaPlaylist(1, 0, true, []segSpec{
		{uri: segRel0, duration: 1.0}, {uri: segRel1, duration: 1.0},
	})
	h := &hlsServer{
		segments: segs,
		playlist: func(n int) (string, int) {
			if n == 1 {
				return v1, http.StatusOK
			}
			return v2, http.StatusOK // reload gains s1 and ENDLIST
		},
	}
	srv := h.start(t)
	col := &collector{}
	c, err := Open(t.Context(), Config{URL: srv.URL + "/live.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	want := len(au0) + len(au1)
	if col.count() != want {
		t.Fatalf("delivered %d AUs across reload, want %d", col.count(), want)
	}
}

func TestExtXGapAdvancesAndSignalsLoss(t *testing.T) {
	s0, au0 := adtsStream(2, 40)
	// After a discontinuity the demuxer holds a lone frame back until it sees what
	// follows. It comes from before the gap, so it must not carry the gap.
	s1, au1 := adtsStream(1, 42)
	s2, au2 := adtsStream(2, 50)
	segs := map[string][]byte{
		segURL0: buildTSSegment(s0, 0x1000, 0x0100),
		segURL1: buildTSSegment(s1, 0x1000, 0x0100),
		segURL2: buildTSSegment(s2, 0x1000, 0x0100),
	}
	body := buildMediaPlaylist(1, 0, true, []segSpec{
		{uri: segRel0, duration: 1.0},
		{uri: segRel1, duration: 1.0, discontinuity: true},
		{uri: "gap.ts", duration: 1.0, gap: true},
		{uri: "gap2.ts", duration: 0.5, gap: true},
		{uri: segRel2, duration: 1.0},
	})
	h := &hlsServer{segments: segs, playlist: func(int) (string, int) { return body, http.StatusOK }}
	srv := h.start(t)
	col := &collector{}
	c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	firstAfterGap := len(au0) + len(au1)
	if want := firstAfterGap + len(au2); col.count() != want {
		t.Fatalf("delivered %d AUs, want %d (gap not fetched)", col.count(), want)
	}
	// The first frame after the two gaps carries both, and no other: two lost segments
	// in SeqGap and their declared 1.5 s in MediaGap. The clock must agree, so PTS steps
	// by the frame duration plus whatever MediaGap reports.
	frameDur := col.frames[1].PTS
	for i, f := range col.frames {
		var want time.Duration
		wantSeqGap := 0
		if i == firstAfterGap {
			want, wantSeqGap = 1500*time.Millisecond, 2
		}
		if f.MediaGap != want || f.SeqGap != wantSeqGap {
			t.Errorf("frame %d MediaGap = %v, SeqGap = %d, want %v and %d", i, f.MediaGap, f.SeqGap, want, wantSeqGap)
		}
		if i > 0 && f.PTS != col.frames[i-1].PTS+frameDur+want {
			t.Errorf("frame %d PTS = %v, want %v after the previous frame", i, f.PTS, frameDur+want)
		}
	}
}

// A playlist can declare more EXT-X-GAP time than a Duration holds (292 years),
// and no segment of it needs a fetch.
func TestExtXGapDurationsSaturate(t *testing.T) {
	col := &collector{}
	c := &Client{cfg: Config{OnFrame: col.onFrame}, demux: &fmp4Demux{}}
	const frameDur = 20 * time.Millisecond
	for range 2 {
		for range 200_000 {
			if err := c.processSegment(mediaSegment{duration: 24 * time.Hour, gap: true}, false); err != nil {
				t.Fatalf("processSegment: %v", err)
			}
		}
		c.deliverAU([]byte{1}, frameDur, time.Unix(1, 0))
	}
	c.deliverAU([]byte{1}, frameDur, time.Unix(1, 0))

	for i, want := range []time.Duration{math.MaxInt64, math.MaxInt64, 0} {
		f := col.frames[i]
		if f.MediaGap != want {
			t.Errorf("frame %d MediaGap = %d, want %d", i, f.MediaGap, want)
		}
		if f.PTS != math.MaxInt64 {
			t.Errorf("frame %d PTS = %d, want it held at the maximum", i, f.PTS)
		}
	}
}

func TestNilOnFrameStillCounts(t *testing.T) {
	stream, aus := adtsStream(3, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	srv := vodServer(t, []string{segURL}, map[string][]byte{segURL: seg})
	c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = c.Wait(t.Context())
	if got := c.Stats().Tracks[0].Packets; got != uint64(len(aus)) {
		t.Errorf("Stats packets with nil OnFrame = %d, want %d", got, len(aus))
	}
}

func TestCloseFromInsideOnFrame(t *testing.T) {
	stream, _ := adtsStream(8, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	srv := vodServer(t, []string{segURL}, map[string][]byte{segURL: seg})
	var c *Client
	// started gates the callback until c is assigned, so reading c inside OnFrame
	// (on the reader goroutine) happens-after the assignment: no data race.
	started := make(chan struct{})
	closed := make(chan struct{})
	var once sync.Once
	cfg := Config{URL: srv.URL + "/vod.m3u8", OnFrame: func(audiostream.Frame) {
		<-started
		once.Do(func() { _ = c.Close(); close(closed) })
	}}
	var err error
	c, err = Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	close(started)
	<-closed
	if werr := c.Wait(t.Context()); werr == nil {
		t.Error("Wait returned nil after Close from OnFrame")
	}
}

func TestWatchdogFiresOnStalledSegment(t *testing.T) {
	stream, _ := adtsStream(2, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	// The playlist references a second segment the server never answers (it
	// blocks), so no segment read completes and the read-idle watchdog fires.
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	body := buildMediaPlaylist(1, 0, true, []segSpec{
		{uri: segRel0, duration: 1.0}, {uri: "stall.ts", duration: 1.0},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/s0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(seg)
		case "/stall.ts":
			// Block until the client cancels the request (the watchdog firing) or
			// the test ends, so the server handler unblocks and Close can complete.
			select {
			case <-block:
			case <-r.Context().Done():
			}
		default:
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	c, err := Open(t.Context(), Config{
		URL:      srv.URL + "/vod.m3u8",
		ReadIdle: 100 * time.Millisecond,
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if werr := c.Wait(t.Context()); !errors.Is(werr, audiostream.ErrReadTimeout) {
		t.Errorf("Wait = %v, want ErrReadTimeout", werr)
	}
}

// A media sequence can jump further than an int holds. The drop is then reported as
// the largest SeqGap, and a gap segment next to it must not wrap the sum.
func TestSequenceJumpNextToGapKeepsSeqGapPositive(t *testing.T) {
	col := &collector{}
	c := &Client{
		cfg:   Config{OnFrame: col.onFrame},
		demux: &fmp4Demux{},
		media: &mediaPlaylist{segments: []mediaSegment{{seq: math.MaxInt + 2, gap: true}}},
	}
	c.processNewSegments()
	c.deliverAU([]byte{1}, time.Millisecond, time.Unix(1, 0))
	if got := col.frames[0].SeqGap; got != math.MaxInt {
		t.Errorf("SeqGap = %d, want %d", got, math.MaxInt)
	}
}

// A frame that is cut off where the audio breaks is counted as malformed there,
// and only once.
func TestCutFrameIsCountedOnce(t *testing.T) {
	es, _ := adtsStream(2, 40)
	next, _ := adtsStream(1, 40)
	seg := buildTSSegment(append(es, next[:20]...), 0x1000, 0x0100)

	t.Run("at a loss", func(t *testing.T) {
		c := &Client{demux: newTSDemux()}
		if err := c.demux.demux(seg, time.Time{}, false, func([]byte, time.Duration, time.Time) {}); err != nil {
			t.Fatalf("demux: %v", err)
		}
		for i := range 2 {
			if err := c.processSegment(mediaSegment{gap: true, duration: time.Second}, false); err != nil {
				t.Fatalf("processSegment: %v", err)
			}
			if got := c.Stats().Tracks[0].Malformed; got != 1 {
				t.Errorf("Malformed = %d after %d gap segments, want 1", got, i+1)
			}
		}
	})
	t.Run("at the end of the stream", func(t *testing.T) {
		body := buildMediaPlaylist(1, 0, true, []segSpec{{uri: segRel0, duration: 1.0}})
		h := &hlsServer{segments: map[string][]byte{segURL0: seg}, playlist: func(int) (string, int) { return body, http.StatusOK }}
		srv := h.start(t)
		c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8"})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = c.Close() }()
		if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
			t.Fatalf("Wait = %v, want ErrStreamEnded", err)
		}
		if got := c.Stats().Tracks[0].Malformed; got != 1 {
			t.Errorf("Malformed = %d at the end of the stream, want 1", got)
		}
	})
}

func TestLiveWindowDropSignalsSeqGap(t *testing.T) {
	fastReload(t)
	s0, au0 := adtsStream(2, 40)
	s1, au1 := adtsStream(1, 42) // held back by the demuxer, as in TestExtXGapAdvancesAndSignalsLoss
	s5, _ := adtsStream(2, 44)
	s6, _ := adtsStream(2, 46)
	segs := map[string][]byte{
		"/s0.ts": buildTSSegment(s0, 0x1000, 0x0100),
		"/s1.ts": buildTSSegment(s1, 0x1000, 0x0100),
		"/s5.ts": buildTSSegment(s5, 0x1000, 0x0100),
		"/s6.ts": buildTSSegment(s6, 0x1000, 0x0100),
	}
	v1 := buildMediaPlaylist(1, 0, false, []segSpec{
		{uri: "s0.ts", duration: 1.0}, {uri: "s1.ts", duration: 1.0, discontinuity: true},
	})
	// The reload jumps MEDIA-SEQUENCE to 5: segments 2,3,4 fell out of the window.
	v2 := buildMediaPlaylist(1, 5, true, []segSpec{
		{uri: "s5.ts", duration: 1.0}, {uri: "s6.ts", duration: 1.0},
	})
	h := &hlsServer{
		segments: segs,
		playlist: func(n int) (string, int) {
			if n == 1 {
				return v1, http.StatusOK
			}
			return v2, http.StatusOK
		},
	}
	srv := h.start(t)
	col := &collector{}
	c, err := Open(t.Context(), Config{URL: srv.URL + "/live.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	// The first frame of s5 (index after s0+s1's AUs) reports the 3 dropped
	// segments (seq 2,3,4) as SeqGap; every other frame reports 0.
	firstAfterDrop := len(au0) + len(au1)
	if col.count() <= firstAfterDrop {
		t.Fatalf("delivered %d frames, expected the post-drop segment too", col.count())
	}
	if got := col.frames[firstAfterDrop].SeqGap; got != 3 {
		t.Errorf("SeqGap at the resume frame = %d, want 3", got)
	}
	for i, f := range col.frames {
		if i != firstAfterDrop && f.SeqGap != 0 {
			t.Errorf("frame %d SeqGap = %d, want 0", i, f.SeqGap)
		}
		// How long the dropped segments were is unknown, so the clock runs on as
		// if nothing were missing and no length is reported.
		if want := time.Duration(i) * col.frames[1].PTS; f.PTS != want || f.MediaGap != 0 {
			t.Errorf("frame %d PTS = %v, MediaGap = %v, want %v and 0", i, f.PTS, f.MediaGap, want)
		}
	}
}

// A frame the demuxer holds back at the end of a segment keeps the time that
// segment was read, whatever releases it.
func TestHeldFrameKeepsReceiveTime(t *testing.T) {
	const reload, fetch = 10 * time.Second, 3 * time.Second
	next := segSpec{uri: segRel2, duration: 1}
	disc := next
	disc.discontinuity = true
	for _, tc := range []struct {
		name string
		seq  uint64 // of the first segment in the reloaded playlist
		segs []segSpec
		want []time.Duration
	}{
		{"next segment", 2, []segSpec{next}, []time.Duration{0, reload + fetch, reload + fetch}},
		{"discontinuity", 2, []segSpec{disc}, []time.Duration{0, reload + fetch, reload + fetch}},
		{"window drop", 5, []segSpec{next}, []time.Duration{0, reload + fetch, reload + fetch}},
		{"end of stream", 1, []segSpec{{uri: segRel1, duration: 1}}, []time.Duration{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				one, _ := adtsStream(1, 40)
				two, _ := adtsStream(2, 40)
				origin := &hlsServer{
					segments: map[string][]byte{
						segURL1: buildTSSegment(one, 0x1000, 0x0100),
						segURL2: buildTSSegment(two, 0x1000, 0x0100),
					},
					playlist: func(int) (string, int) { return buildMediaPlaylist(10, tc.seq, true, tc.segs), http.StatusOK },
				}
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == segURL2 {
						time.Sleep(fetch)
					}
					origin.ServeHTTP(w, r)
				})
				start := time.Now()
				var got []time.Duration
				cfg := &Config{OnFrame: func(f audiostream.Frame) { got = append(got, f.ReceivedAt.Sub(start)) }}
				c := newMemClient(t, handler, cfg, newTSDemux(),
					&mediaPlaylist{targetDuration: reload, segments: []mediaSegment{{seq: 1, uri: memHost + segURL1}}})
				// Open leaves the frames of its segment behind, read before the reader starts.
				c.pending = []pendingAU{{data: []byte{1}, readAt: start.Add(-time.Second)}}
				go c.reader()
				if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
					t.Errorf("Wait = %v, want ErrStreamEnded", err)
				}
				if want := slices.Concat([]time.Duration{-time.Second}, tc.want); !slices.Equal(got, want) {
					t.Errorf("frames received at %v, want %v", got, want)
				}
			})
		})
	}
}

func TestReloadDelayCadence(t *testing.T) {
	// A reload that delivered new segments waits a full target duration; one that
	// did not waits half; a non-positive target falls back to DefaultTimeout.
	if got := reloadDelayFor(10*time.Second, true); got != 10*time.Second {
		t.Errorf("delivered cadence = %v, want 10s", got)
	}
	if got := reloadDelayFor(10*time.Second, false); got != 5*time.Second {
		t.Errorf("unchanged cadence = %v, want 5s", got)
	}
	if got := reloadDelayFor(0, true); got != DefaultTimeout {
		t.Errorf("zero-target delivered = %v, want DefaultTimeout", got)
	}
	if got := reloadDelayFor(0, false); got != DefaultTimeout/2 {
		t.Errorf("zero-target unchanged = %v, want DefaultTimeout/2", got)
	}
}

func TestCredentialsAttachedSameHostStrippedOnCrossHostRedirect(t *testing.T) {
	stream, _ := adtsStream(2, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	var originGotAuth, cdnGotAuth atomic.Bool
	// The CDN (a different host:port) serves the real segment and records whether
	// it received an Authorization header.
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			cdnGotAuth.Store(true)
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(seg)
	}))
	t.Cleanup(cdn.Close)
	// The origin serves the playlist (recording auth) and redirects the segment
	// request cross-host to the CDN.
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			originGotAuth.Store(true)
		}
		switch r.URL.Path {
		case "/seg.ts":
			http.Redirect(w, r, cdn.URL+"/real.ts", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(buildMediaPlaylist(1, 0, true, []segSpec{{uri: "seg.ts", duration: 1.0}})))
		}
	}))
	t.Cleanup(origin.Close)

	c, err := Open(t.Context(), Config{
		URL:         origin.URL + "/vod.m3u8",
		Username:    "u",
		Password:    "p",
		InsecureTLS: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close() }()
	if !originGotAuth.Load() {
		t.Error("origin (same host, https) did not receive Basic credentials")
	}
	if cdnGotAuth.Load() {
		t.Error("credentials leaked to the CDN across a cross-host redirect")
	}
}

func TestOpenInvalidURL(t *testing.T) {
	for _, u := range []string{"", "ftp://h/x.m3u8", "http://h:99999/x.m3u8"} {
		if _, err := Open(t.Context(), Config{URL: u}); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("Open(%q) = %v, want ErrInvalidURL", u, err)
		}
	}
}

func TestOpenBadStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	_, err := Open(t.Context(), Config{URL: srv.URL + "/missing.m3u8"})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Errorf("Open = %v, want *StatusError 404", err)
	}
	if !errors.Is(err, ErrBadStatus) {
		t.Errorf("Open error does not match ErrBadStatus: %v", err)
	}
}

func TestOpenMalformedPlaylist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("this is not a playlist"))
	}))
	t.Cleanup(srv.Close)
	if _, err := Open(t.Context(), Config{URL: srv.URL + "/x.m3u8"}); !errors.Is(err, ErrMalformedPlaylist) {
		t.Errorf("Open = %v, want ErrMalformedPlaylist", err)
	}
}

func TestOpenPlaylistTooLarge(t *testing.T) {
	big := make([]byte, 1024)
	for i := range big {
		big[i] = 'a'
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(big)
	}))
	t.Cleanup(srv.Close)
	_, err := Open(t.Context(), Config{URL: srv.URL + "/x.m3u8", MaxPlaylistBytes: 256})
	if !errors.Is(err, ErrPlaylistTooLarge) {
		t.Errorf("Open = %v, want ErrPlaylistTooLarge", err)
	}
}

func TestOpenSegmentTooLarge(t *testing.T) {
	stream, _ := adtsStream(3, 40)
	seg := buildTSSegment(stream, 0x1000, 0x0100)
	srv := vodServer(t, []string{segURL}, map[string][]byte{segURL: seg})
	_, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8", MaxSegmentBytes: 100})
	if !errors.Is(err, ErrSegmentTooLarge) {
		t.Errorf("Open = %v, want ErrSegmentTooLarge", err)
	}
}

func TestInfoStripsCredentials(t *testing.T) {
	srv := vodServer(t, []string{segURL}, map[string][]byte{
		segURL: buildTSSegment(func() []byte { s, _ := adtsStream(2, 40); return s }(), 0x1000, 0x0100),
	})
	c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8", Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = c.Close() }()
	if got := c.Info().URL; got != srv.URL+"/vod.m3u8" {
		t.Errorf("Info().URL = %q, should carry no credentials", got)
	}
}

func TestOpenExpiredContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Open(ctx, Config{URL: "https://h/x.m3u8"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Open with cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestOpenUnsupportedCodecEndToEnd(t *testing.T) {
	// A segment whose PMT declares a non-AAC audio stream_type must surface
	// ErrUnsupportedCodec from Open, not a bare "no audio" verdict. This is the
	// client-level counterpart to the demux unit test: the error must propagate
	// through Open's first-segment handshake.
	for _, tc := range []struct {
		name       string
		streamType byte
	}{
		{"mp3-a", streamTypeMP3a},
		{"mp3-b", streamTypeMP3b},
		{"latm", streamTypeLATM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, _ := adtsStream(2, 40)
			seg := buildTSSegmentType(stream, 0x1000, 0x0100, tc.streamType)
			srv := vodServer(t, []string{segURL0}, map[string][]byte{segURL0: seg})
			if _, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8"}); !errors.Is(err, ErrUnsupportedCodec) {
				t.Fatalf("Open with stream_type %#x = %v, want ErrUnsupportedCodec", tc.streamType, err)
			}
		})
	}
}

func TestDiscontinuityDrivesDemuxResetEndToEnd(t *testing.T) {
	// A media playlist carrying EXT-X-DISCONTINUITY before its second segment must
	// drive a demux reset through the client: both segments' access units arrive,
	// in order and byte-identical, with strictly increasing PTS. The internal
	// framer reset is covered by the demux unit test; here we prove the tag threads
	// parse -> processSegment discontinuity flag -> demux end to end.
	s0, au0 := adtsStream(2, 40)
	s1, au1 := adtsStream(2, 48)
	segs := map[string][]byte{
		segURL0: buildTSSegment(s0, 0x1000, 0x0100),
		segURL1: buildTSSegment(s1, 0x1000, 0x0100),
	}
	body := buildMediaPlaylist(1, 0, true, []segSpec{
		{uri: segRel0, duration: 1.0},
		{uri: segRel1, duration: 1.0, discontinuity: true},
	})
	h := &hlsServer{
		segments: segs,
		playlist: func(int) (string, int) { return body, http.StatusOK },
	}
	srv := h.start(t)
	col := &collector{}
	c, err := Open(t.Context(), Config{URL: srv.URL + "/vod.m3u8", OnFrame: col.onFrame})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Wait(t.Context()); !errors.Is(err, ErrStreamEnded) {
		t.Fatalf("Wait = %v, want ErrStreamEnded", err)
	}
	want := append(slices.Clone(au0), au1...)
	if col.count() != len(want) {
		t.Fatalf("delivered %d AUs across the discontinuity, want %d", col.count(), len(want))
	}
	for i := range want {
		if !bytes.Equal(col.datas[i], want[i]) {
			t.Errorf("AU %d bytes mismatch across the discontinuity", i)
		}
	}
	var prev time.Duration = -1
	for i, f := range col.frames {
		if i > 0 && f.PTS <= prev {
			t.Errorf("frame %d PTS %v not strictly increasing (prev %v)", i, f.PTS, prev)
		}
		prev = f.PTS
	}
}
