package audiostream

// Codec identifies a track's payload format. It is a sealed sum type:
// the variants below are the only implementations.
type Codec interface {
	isCodec()
}

// CodecUpdate is the value handed to Config.OnCodecUpdate when a track's codec
// configuration is resolved from the media stream after Describe. It mirrors
// the single-struct shape of Frame (handed to Config.OnFrame) so both callbacks
// read the same way, and so an update reason or timestamp can be added later
// without another signature break.
//
// TrackID is the track whose codec was resolved. Codec is the resolved codec
// value; for in-band MP4A-LATM (cpresent=1) it carries an AudioSpecificConfig
// that Describe did not report, or one that replaces it. The Codec value and any
// slices it carries (notably AudioSpecificConfig) are owned by the callee only
// for the duration of the call; copy what you need to retain it.
type CodecUpdate struct {
	TrackID int
	Codec   Codec
}

// CodecAAC is MPEG-4 AAC audio. AudioSpecificConfig carries the raw ASC
// bytes from the SDP fmtp config attribute, ready to hand to a decoder
// such as github.com/tphakala/go-aac.
type CodecAAC struct {
	AudioSpecificConfig []byte
}

func (CodecAAC) isCodec() {}

// CodecOpus is Opus audio (RFC 7587: always signaled as opus/48000/2).
type CodecOpus struct{}

func (CodecOpus) isCodec() {}

// CodecMP3 is MPEG-1/2/2.5 Audio Layer III (and the Layer I/II frames that
// share the same framing). httpsource frames a raw MP3 byte stream (an Icecast
// or SHOUTcast radio endpoint, or a progressive MP3 response) into individual
// coded frames; the library never decodes them, so a CodecMP3 track is
// delivered as KindCompressed for the consumer to decode. It carries no
// parameters: an MP3 frame is self-describing (its 4-byte header names the
// sample rate, channel mode, and bitrate), unlike AAC, whose decoder needs the
// out-of-band AudioSpecificConfig.
type CodecMP3 struct{}

func (CodecMP3) isCodec() {}

// CodecG711 is G.711 audio; Law distinguishes PCMU from PCMA.
type CodecG711 struct {
	Law Law
}

func (CodecG711) isCodec() {}

// CodecG726 is ITU-T G.726 ADPCM audio (RFC 3551, 16/24/32/40 kbps). Like
// G.711 it is delivered expanded to little-endian s16le PCM: the library runs
// the ADPCM decoder as part of depacketization, so a CodecG726 track is
// KindPCMS16LE, not KindCompressed. BitRate selects the codeword width the
// depacketizer unpacks. ClockRate is the RTP clock in Hz and Channels the
// channel count, both from the rtpmap (or the RFC 3551 defaults of 8000/1),
// enough to interpret the delivered PCM.
//
// Packing selects the codeword bit order: G726PackingRFC3551 for the plain
// G726-NN rtpmap names and G726PackingAAL2 for the AAL2-G726-NN names, which
// carry the same codewords in the opposite bit order. The zero value is the
// plain RFC 3551 order.
//
// G.726 is a single-channel format at an 8 kHz clock (RFC 3551/4856 define no
// channels parameter and fix the rate at 8000 Hz), and the decoder carries one
// adaptive predictor and quantizer state, so it decodes one 8 kHz channel.
// ClockRate is therefore always 8000 and Channels always 1 for a resolved
// CodecG726; a track advertising a different clock or channel count is left as
// CodecUnknown rather than mis-decoded or mis-timed.
type CodecG726 struct {
	BitRate   G726BitRate
	Packing   G726Packing
	ClockRate int
	Channels  int
}

func (CodecG726) isCodec() {}

// CodecL16 is uncompressed 16-bit linear PCM (RFC 3551 "L16"). Frames are
// delivered as little-endian s16le PCM: the library byte-swaps the big-endian
// (network byte order) RTP payload before delivery, so an L16 track and a
// G.711 track hand the consumer PCM in the same byte order. ClockRate is the
// RTP clock in Hz and Channels the channel count, both from the rtpmap (or the
// RFC 3551 static payload-type default), enough to interpret the samples.
type CodecL16 struct {
	ClockRate int
	Channels  int
}

func (CodecL16) isCodec() {}

// CodecUnknown is a track whose rtpmap was not recognized. It can still
// be set up; its frames carry raw RTP payloads without depacketization.
type CodecUnknown struct {
	RTPMap string
}

func (CodecUnknown) isCodec() {}

// CodecMP4ALATM is MPEG-4 AAC carried in MP4A-LATM (RFC 3016).
// StreamMuxConfig holds the raw StreamMuxConfig bytes from the SDP config=
// (which for LATM is a StreamMuxConfig, not a bare AudioSpecificConfig), and
// MuxConfigPresent mirrors the fmtp cpresent parameter. MuxConfigPresent alone
// selects the mode: true means each AudioMuxElement carries the StreamMuxConfig
// in-band (StreamMuxConfig here is then typically nil), false means it is
// out-of-band in StreamMuxConfig.
//
// AudioSpecificConfig is the AAC ASC bytes a decoder needs. Describe extracts it
// from StreamMuxConfig in both modes. It is nil when the SDP carries no config=
// or one that does not parse; for an in-band track it then arrives through
// Config.OnCodecUpdate, which also reports a later packet's config when it
// differs. This mirrors CodecAAC.AudioSpecificConfig, so a consumer handles both
// codecs the same way once the field is populated.
type CodecMP4ALATM struct {
	StreamMuxConfig     []byte
	MuxConfigPresent    bool
	AudioSpecificConfig []byte
}

func (CodecMP4ALATM) isCodec() {}

// CodecFLAC is FLAC (Free Lossless Audio Codec, RFC 9639) carried over RTP as a
// stream of raw FLAC frames: one frame per RTP packet, or a single frame
// fragmented across packets. The RTP marker bit is set on an unfragmented
// single-packet frame and on the last fragment of a fragmented one. Like AAC and
// Opus it is delivered as KindCompressed: the library reassembles and reports each
// FLAC frame but never decodes it, so a CodecFLAC frame is handed to a FLAC
// decoder unchanged.
//
// StreamInfo carries the raw 34-byte FLAC STREAMINFO metadata block when the SDP
// fmtp advertised a well-formed one (the streaminfo= parameter, base64-decoded to
// exactly 34 bytes), and is nil otherwise: absent, or a value that does not
// decode to a full 34-byte block, leaves it nil so a decoder falls back to the
// frame headers rather than trusting truncated or oversized metadata. Its content
// is not otherwise validated. It is out-of-band configuration a decoder can use
// to initialize (sample rate, channel count, bit depth, block-size bounds)
// without scanning the bitstream, mirroring how CodecAAC.AudioSpecificConfig
// carries the AAC ASC. As
// with every KindCompressed codec, the true output geometry comes from the
// decoder (or the STREAMINFO / frame headers), not from the SDP rtpmap, so no
// sample rate or channel count is exposed here: the transport's advertised clock
// cannot be trusted for compressed audio.
type CodecFLAC struct {
	StreamInfo []byte
}

func (CodecFLAC) isCodec() {}
