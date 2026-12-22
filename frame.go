package audiostream

import "time"

// Frame is one depacketized unit delivered to the consumer: an AAC
// access unit, one Opus packet, a block of G.711 samples converted to
// s16le PCM, or a raw RTP payload for unknown codecs.
//
// Data is valid only for the duration of the delivery callback; the
// library reuses buffers. Consumers that retain audio must copy.
type Frame struct {
	// TrackID is the ID of the track this frame belongs to.
	TrackID int
	// Data is the frame payload. Ownership stays with the library.
	Data []byte
	// RTPTime is the raw 32-bit RTP timestamp of the packet that
	// completed this frame. Pass it to TrackStats.SenderClock.WallClock
	// to map it to the sender's wall clock when the track has a Sender
	// Report.
	RTPTime uint32
	// PTS is the presentation time relative to the first received
	// frame of the track. For an RTP source it is computed from the
	// unwrapped RTP timestamp and the track clock rate. It goes on when
	// the sender's clock steps back by clearly more than half a second,
	// follows a smaller step back as jitter, and starts over at 0 with a
	// new SSRC. The package documentation of each source lists the
	// exceptions.
	PTS time.Duration
	// ReceivedAt is the local receive time of the completing packet.
	ReceivedAt time.Time
	// SeqGap is the number of RTP packets lost immediately before
	// this frame, derived from sequence number tracking.
	SeqGap int
	// MediaGap is the media time missing immediately before this frame on the
	// sender's own timeline, also when no packet was lost. It says that there is
	// no media for this span, not that media was lost: Opus discontinuous
	// transmission (DTX) produces the same value during silence. Fill the span
	// with silence and do not count it as loss. Lost packets normally show up in
	// both SeqGap and MediaGap, so do not add the two together.
	//
	// It is measured against all the media delivered so far, repeated packets
	// aside, and not against the previous frame alone. A consumer that inserts
	// MediaGap of silence before each frame therefore stays aligned with the sender
	// even when its timestamps jitter. In return, a gap that follows overlapping
	// timestamps is reported short by the overlap, normally at most about half a
	// second. For some codecs measuring begins only after a while and can start
	// over; what is missing while it is off is never reported.
	//
	// It is never negative. 0 means that nothing is missing or that the gap was
	// not measured: not every source and codec can tell, and the package
	// documentation of each source lists what it measures.
	//
	// The value comes from the peer and can be hours long, so bound it before
	// allocating. A sender that declares the wrong clock rate or channel count
	// makes it wrong, possibly on every frame.
	MediaGap time.Duration
}
