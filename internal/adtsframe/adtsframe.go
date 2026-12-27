// Package adtsframe frames a raw ADTS (MPEG-2/4 AAC) byte stream into whole raw
// access units. It buffers bytes across feeds, resynchronizes past leading
// garbage or a false sync with a next-frame consistency check, strips each
// frame's ADTS header, and drops a multi-block frame it cannot split. It never
// decodes.
//
// It is the shared framer behind the httpsource (progressive/Icecast ADTS AAC)
// and hlssource (AAC elementary stream demuxed from MPEG-TS) sources, so both
// cut an ADTS byte stream the same way and both synthesize the byte-identical
// AudioSpecificConfig an RTSP AAC track resolves from its SDP. A Stream is not
// safe for concurrent use; the owning reader goroutine drives it.
package adtsframe

import (
	"slices"
	"time"

	"github.com/tphakala/go-audio-stream/internal/adts"
)

// Stream frames a raw ADTS byte stream into raw access units. Construct one with
// NewStream so its buffer is pre-sized; the zero value works but reallocates on
// the first feeds. It is not safe for concurrent use.
type Stream struct {
	// buf holds unconsumed bytes; off is the read cursor into it. A frame is
	// returned as a sub-slice of buf[off:], valid only until the next Feed or
	// Compact, matching the library's reader-owns-Data contract.
	buf []byte
	off int
	// synced is set once a frame has been confirmed by a following valid header.
	// A synced stream trusts a frame with no lookahead left (the stream tail) or with
	// a tag behind it.
	synced bool
	// ended is set at end of stream: the final frame is then delivered without a
	// following header to confirm it, and a header whose frame is not whole no longer
	// holds up the frames behind it.
	ended bool
	// gaps counts discard events (leading garbage, a false sync, a dropped
	// multi-block frame, or a truncated final frame). It is the framer's
	// malformed-frame equivalent.
	gaps uint64
	// hdr is the parsed header of the most recently delivered frame, so a caller
	// can synthesize the AudioSpecificConfig without reparsing. It is the zero
	// header until the first frame is delivered.
	hdr adts.Header
	// marks say when the buffered bytes were received, for FeedAt; without it there
	// are none. Each covers at least one byte that the one before it does not, so
	// they never outgrow the buffer.
	marks []mark
}

// mark records that the bytes of the buffer up to end, from where the previous
// mark ends, were received at at.
type mark struct {
	end int
	at  time.Time
}

// NewStream returns a Stream whose buffer is pre-allocated to sizeHint bytes, so
// a steady feed of that size plus a frame's worth of lookahead does not
// repeatedly grow it. A non-positive sizeHint just starts from an empty buffer.
func NewStream(sizeHint int) *Stream {
	if sizeHint < 0 {
		sizeHint = 0
	}
	return &Stream{buf: make([]byte, 0, sizeHint)}
}

// Reset returns the Stream to its initial state. It keeps the buffer, which ends
// the validity of every slice NextFrame returned.
func (s *Stream) Reset() { *s = Stream{buf: s.buf[:0], marks: s.marks[:0]} }

// Feed appends freshly read bytes to the buffer.
func (s *Stream) Feed(p []byte) { s.buf = append(s.buf, p...) }

// FeedAt is Feed for a caller that needs ReceivedAt: at is when p was received.
func (s *Stream) FeedAt(p []byte, at time.Time) {
	if len(p) == 0 {
		return
	}
	s.Feed(p)
	if n := len(s.marks); n > 0 && s.marks[n-1].at.Equal(at) {
		s.marks[n-1].end = len(s.buf)
		return
	}
	s.marks = append(s.marks, mark{end: len(s.buf), at: at})
}

// ReceivedAt returns when the last byte of the frame that NextFrame has just
// returned was received. For a frame that NextFrame held back, that is before the
// feed that released it. Ask before the next call of NextFrame, Compact or Reset,
// and only on a Stream that is fed with FeedAt alone.
func (s *Stream) ReceivedAt() time.Time {
	// The frame ends at off, so this is the first mark that reaches that far.
	for _, m := range s.marks {
		if m.end >= s.off {
			return m.at
		}
	}
	return time.Time{}
}

// NextFrame returns the next deliverable raw access unit (its ADTS header
// stripped) and its presentation duration, or ok=false when the buffer holds no
// confirmable whole frame yet. A multi-block frame is dropped and counted, since
// the fixed header carries no per-block boundary to split it on. The returned
// slice aliases the buffer and is valid only until the next Feed or Compact.
func (s *Stream) NextFrame() (data []byte, dur time.Duration, ok bool) {
	for {
		rem := s.buf[s.off:]
		i, h, found := Scan(rem)
		if !found {
			s.dropUnsynced(len(rem))
			return nil, 0, false
		}
		if i > 0 {
			// Bytes before the header are garbage.
			s.discard(i)
			rem = s.buf[s.off:]
		}
		if len(rem) < h.FrameLen {
			next := s.nextWhole(rem)
			if next == 0 {
				return nil, 0, false // wait for the whole frame
			}
			s.discard(next)
			continue
		}
		if len(rem) >= h.FrameLen+adts.MinHeaderLen {
			next := rem[h.FrameLen:]
			if Consistent(next, h) {
				s.synced = true
			} else if !s.synced || !isTag(next) {
				// A false sync: the bytes at the next-frame offset are not a
				// consistent ADTS header. Advance one byte and rescan.
				s.discard(1)
				continue
			}
		} else if !s.synced && !s.ended {
			// The first sync cannot be confirmed yet and more bytes may arrive.
			return nil, 0, false
		}
		frame := s.buf[s.off : s.off+h.FrameLen]
		s.off += h.FrameLen
		if h.NumRawBlocks > 0 {
			// Multi-block ADTS: the fixed header gives no per-block boundary, so
			// the access units cannot be separated without a full decode. Drop
			// the frame and count it, rather than deliver concatenated blocks a
			// decoder would misread as one access unit.
			s.gaps++
			continue
		}
		s.hdr = h
		return frame[h.HeaderLen:], frameDuration(h), true
	}
}

// nextWhole returns where the next whole frame in rem starts, for a rem that begins
// with a header whose frame it does not hold. It returns 0 when there is none, and
// before the end of the stream, when the missing bytes may still arrive.
//
// Such a header is false, its frame was cut off, or it is the last frame of a stream
// that ended early. In the last case what follows is payload, where a header can turn
// up by chance. So a frame counts only when a header of the same configuration
// follows it, or when it ends exactly at the end of the stream and has the
// configuration of the last frame delivered.
func (s *Stream) nextWhole(rem []byte) int {
	if !s.ended {
		return 0
	}
	for at := 1; ; at++ {
		i, h, found := Scan(rem[at:])
		if !found {
			return 0
		}
		at += i
		end := at + h.FrameLen
		if end+adts.MinHeaderLen <= len(rem) && Consistent(rem[end:], h) ||
			end == len(rem) && s.hdr.FrameLen > 0 && sameConfig(h, s.hdr) {
			return at
		}
	}
}

// Header returns the parsed ADTS header of the most recently delivered frame.
// The returned header is the zero value until NextFrame has delivered a frame.
// Its AudioSpecificConfig method synthesizes the ASC an AAC decoder needs, so a
// demuxer can report the same descriptor an RTSP or httpsource AAC track carries.
func (s *Stream) Header() adts.Header { return s.hdr }

// Confirmed reports whether a header has confirmed the frame that NextFrame has just
// returned, or one before it in the same run. At the end of a stream NextFrame also
// returns a last frame for which that is not so, and which can be a false header.
func (s *Stream) Confirmed() bool { return s.synced }

// Compact slides the unconsumed bytes to the front so the buffer tracks the
// backlog rather than the whole stream. It runs after each drain, once every
// returned frame slice has been delivered.
func (s *Stream) Compact() {
	if s.off == 0 {
		return
	}
	n := copy(s.buf, s.buf[s.off:])
	s.buf = s.buf[:n]
	s.marks = slices.DeleteFunc(s.marks, func(m mark) bool { return m.end <= s.off })
	for i := range s.marks {
		s.marks[i].end -= s.off
	}
	s.off = 0
}

// SetEOF marks the stream ended, so that NextFrame delivers the final frame without
// a following header to confirm it. Behind a header whose own frame never arrived in
// full, it delivers the whole frames that nextWhole can tell from payload.
func (s *Stream) SetEOF() { s.ended = true }

// Finish counts a truncated final frame once, called after the EOF drain when
// unconsumed bytes remain that hold no whole frame.
func (s *Stream) Finish() {
	if len(s.buf)-s.off > 0 {
		s.gaps++
	}
}

// GapCount is the running discard count, surfaced as the source's malformed
// counter.
func (s *Stream) GapCount() uint64 { return s.gaps }

// discard advances past n unusable bytes and counts one gap. Sync is lost with them,
// so the next candidate must be confirmed again.
func (s *Stream) discard(n int) {
	s.off += n
	s.synced = false
	s.gaps++
}

// dropUnsynced discards a run with no header, keeping only a short tail that may
// hold the start of a header split across feeds, so the search bounds memory
// without losing a sync that straddles a feed boundary.
func (s *Stream) dropUnsynced(remLen int) {
	keep := adts.MinHeaderLen - 1
	if remLen <= keep {
		// Only a short tail is left: it may be the front of a header split
		// across feeds, so keep waiting without disturbing an established sync.
		return
	}
	s.off += remLen - keep
	// A full buffer with no valid header means sync is lost: a later candidate
	// with no lookahead must be reconfirmed, not delivered on the stale flag.
	s.synced = false
	s.gaps++
}

// Scan finds the first valid ADTS frame header in rem, returning its index
// and parsed geometry. The 0xFF plus syncword-low-nibble-and-layer prefilter
// (b[1] high nibble 0xF and layer bits 0) skips the parse for the common
// non-sync byte before validating a candidate. It is exported for the same
// Open-time probe as Consistent.
func Scan(rem []byte) (int, adts.Header, bool) {
	for i := 0; i+adts.MinHeaderLen <= len(rem); i++ {
		if rem[i] != 0xFF || rem[i+1]&0xF6 != 0xF0 {
			continue
		}
		if h, err := adts.Parse(rem[i:]); err == nil {
			return i, h, true
		}
	}
	return 0, adts.Header{}, false
}

// Consistent reports whether next begins with a valid ADTS header carrying the
// same codec configuration (object type, sampling index, channel config) as h.
// It is the false-sync guard: a coincidental sync inside a frame's payload will
// not usually parse, and if it does will not carry the same config. Frame length
// is deliberately not compared, since a VBR stream varies it per frame. next
// must hold at least adts.MinHeaderLen bytes. It is exported so an Open-time ASC
// probe (httpsource) can confirm a candidate frame the same way the framer does.
func Consistent(next []byte, h adts.Header) bool {
	n, err := adts.Parse(next)
	return err == nil && sameConfig(n, h)
}

// isTag reports whether next, the bytes behind a frame, begins with a tag (ID3v1,
// ID3v2 or APE). Anything else there can as well mean that the frame lost bytes. next
// must hold at least adts.MinHeaderLen bytes.
func isTag(next []byte) bool {
	return string(next[:3]) == "TAG" || string(next[:3]) == "ID3" || string(next[:6]) == "APETAG"
}

// sameConfig reports whether a and b carry the same codec configuration.
func sameConfig(a, b adts.Header) bool {
	return a.AudioObjectType == b.AudioObjectType &&
		a.SampleRateIndex == b.SampleRateIndex &&
		a.ChannelConfig == b.ChannelConfig
}

// frameDuration is one AAC frame's presentation duration, 1024 samples over the
// frame's sample rate. A non-positive rate, which a parsed header never
// produces, yields 0 so a malformed frame does not advance the clock.
func frameDuration(h adts.Header) time.Duration {
	if h.SampleRate <= 0 {
		return 0
	}
	return time.Duration(adts.SamplesPerFrame) * time.Second / time.Duration(h.SampleRate)
}
