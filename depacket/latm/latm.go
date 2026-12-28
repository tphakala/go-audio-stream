package latm

import (
	"errors"
	"fmt"

	"github.com/tphakala/go-audio-stream/internal/asc"
)

// Caps on a single payload. All input is untrusted; these bounds keep a
// hostile payload from exhausting memory or CPU.
const (
	// MaxSubFrames is the largest number of subframe access units this
	// package extracts from one AudioMuxElement. A StreamMuxConfig declaring
	// more yields ErrUnsupportedMux.
	MaxSubFrames = 64
	// MaxMuxSlotBytes is the largest single access unit, in bytes, the
	// PayloadLengthInfo byte-sum may declare. A larger value yields
	// ErrPayloadOverflow. An element split over several packets is capped at the
	// same size, about what a single packet can hold.
	MaxMuxSlotBytes = 64 * 1024
	// MaxStreamMuxConfigBytes caps the out-of-band StreamMuxConfig parse:
	// parseStreamMuxConfig truncates its input to this many bytes before
	// parsing, so a malformed escape-coded field cannot loop unbounded. The
	// in-band parse reads from the RTP payload buffer instead and is bounded by
	// the payload length, so this cap does not apply there.
	MaxStreamMuxConfigBytes = 512
	// MaxMuxElements caps the number of AudioMuxElements consumed from one RTP
	// payload (RFC 3016 permits more than one). Realistic senders pack one or a
	// few; 64 bounds the outer element loop, and with MaxSubFrames it bounds the
	// total access units per payload at MaxMuxElements*MaxSubFrames. A payload
	// carrying more (after any trailing-zero padding is stopped) has its leading
	// MaxMuxElements delivered and the rest dropped.
	MaxMuxElements = 64
)

// Sentinel errors. New and Depacketize return one of these, matched with
// errors.Is (a returned error may wrap a sentinel for context via fmt.Errorf
// with %w), and never panic.
var (
	// ErrConfigInvalid is returned by New when Config is inconsistent: an
	// out-of-band mode with an empty StreamMuxConfig.
	ErrConfigInvalid = errors.New("latm: invalid config")
	// ErrUnsupportedMux is returned when the StreamMuxConfig uses a shape
	// this package does not support: audioMuxVersion != 0,
	// allStreamsSameTimeFraming != 1, numProgram != 0, numLayer != 0,
	// frameLengthType != 0, numSubFrames+1 > MaxSubFrames, or more than
	// MaxMuxSlotBytes of other data. Also when the first payload after a loss holds
	// more than MaxMuxElements elements.
	ErrUnsupportedMux = errors.New("latm: unsupported mux configuration")
	// ErrUnsupportedASC is returned when the AudioSpecificConfig uses an
	// audio object type this package's length parse does not cover.
	ErrUnsupportedASC = errors.New("latm: unsupported audio-specific-config")
	// ErrNoConfig is returned when an in-band AudioMuxElement sets
	// useSameStreamMux before any StreamMuxConfig has been received.
	ErrNoConfig = errors.New("latm: useSameStreamMux with no prior config")
	// ErrTruncated is returned when the payload ends before a declared field,
	// length group, payload byte count, or the other data is complete.
	ErrTruncated = errors.New("latm: truncated AudioMuxElement")
	// ErrPayloadOverflow is returned when a MuxSlotLengthBytes value exceeds
	// MaxMuxSlotBytes or the payload data present, or a split element exceeds
	// MaxMuxSlotBytes.
	ErrPayloadOverflow = errors.New("latm: payload length exceeds available data")
)

// Config configures a Depacketizer. The caller maps these from its SDP fmtp
// parameters for an MP4A-LATM track (see sdp.LATMParams): MuxConfigPresent
// from cpresent, StreamMuxConfig from the config= hex.
type Config struct {
	// MuxConfigPresent mirrors RFC 3016 cpresent. False means the
	// StreamMuxConfig is out-of-band in StreamMuxConfig; true means each
	// AudioMuxElement carries it in-band (or reuses a retained one).
	MuxConfigPresent bool
	// StreamMuxConfig is the StreamMuxConfig bytes carried in the SDP config=
	// value for a LATM track (a StreamMuxConfig, not a bare
	// AudioSpecificConfig). It may end after the AudioSpecificConfig, as
	// GStreamer sends it. Required when MuxConfigPresent is false. When
	// MuxConfigPresent is true it is optional: RFC 3016 permits a config=
	// alongside cpresent=1 as an initial in-band StreamMuxConfig, so when
	// present it seeds the retained config and a first AudioMuxElement that
	// sets useSameStreamMux=1 reuses it instead of failing with ErrNoConfig. A
	// malformed seed in this mode is ignored rather than fatal.
	StreamMuxConfig []byte
}

// AU is one depacketized access unit: the AAC bytes and how long they last.
// Each unit carries its own length because a payload can change the config
// between two of them. In out-of-band mode (Config.MuxConfigPresent == false) Data
// aliases the input payload passed to Depacketize, or an internal buffer when the
// element came in several packets. In in-band mode Data always aliases an internal
// buffer: the in-band payload bytes are bit-misaligned in the AudioMuxElement, so
// they are repacked MSB-first into it and cannot alias the input directly. Either
// way, Data is valid only until the next Depacketize, DropPartial or Reset call;
// copy to retain.
type AU struct {
	// Data is the raw AAC access-unit bytes, ready for an AAC decoder such as
	// github.com/tphakala/go-aac.
	Data []byte
	// Samples is the length of the unit in samples per channel at SampleRate:
	// 1024 or 960.
	Samples int
	// SampleRate is the core sampling rate in Hz, which SBR can double in the
	// decoder. It is 0 when the config names no usable rate.
	SampleRate int
}

// Depacketizer turns MP4A-LATM RTP payloads into AAC access units. It retains
// the StreamMuxConfig (out-of-band from New, or in-band across packets when
// useSameStreamMux is set) and the packets of an element that is not complete
// yet, so one Depacketizer serves one RTP stream and is not safe for concurrent use.
type Depacketizer struct {
	cfg        Config
	smc        streamMuxConfig
	haveSMC    bool
	asc        []byte
	samples    int // AU.Samples and AU.SampleRate under asc
	sampleRate int
	inBandData []byte // reused scratch for in-band AU bytes repacked MSB-first from the bit-misaligned payload
	ascBuf     []byte // reused scratch backing for the in-band ASC, double-buffered with asc so a mid-parse failure cannot corrupt the retained config
	aus        []AU   // reused scratch across calls

	frag      []byte // the packets so far of the element being put together, empty when there is none
	fragTime  uint32 // the RTP timestamp they share
	afterLoss bool   // the next payload can be the end of an element that began in a lost one
}

// New validates cfg and returns a Depacketizer. For the out-of-band mode it
// parses Config.StreamMuxConfig once, extracting the ASC and mux parameters,
// and returns ErrConfigInvalid or ErrUnsupportedMux/ErrUnsupportedASC on a bad
// config. For the in-band mode it returns a Depacketizer that learns the
// config from the first packet; when Config.StreamMuxConfig is non-empty there
// (an RFC 3016 config= alongside cpresent=1), it seeds the retained config from
// those bytes so a first packet that reuses the config still decodes. A
// malformed seed in the in-band mode is ignored, not fatal.
func New(cfg Config) (*Depacketizer, error) {
	// A session can be joined in the middle of an element.
	d := &Depacketizer{cfg: cfg, afterLoss: true}
	if cfg.MuxConfigPresent {
		// RFC 3016 permits an SDP config= (a StreamMuxConfig) alongside
		// cpresent=1 as an initial in-band StreamMuxConfig. Seed the retained
		// config from it when present, so a camera whose first AudioMuxElement
		// sets useSameStreamMux=1 (never sending an inline config) decodes
		// immediately instead of stalling with ErrNoConfig. applySeed is a
		// no-op when no seed is configured or it does not parse: the seed is
		// optional and the stream can still self-describe via a later
		// useSameStreamMux=0 packet, so an unusable seed degrades to the
		// seedless in-band behavior rather than forcing raw fallback.
		d.applySeed()
		return d, nil
	}

	if len(cfg.StreamMuxConfig) == 0 {
		return nil, fmt.Errorf("%w: out-of-band mode requires a non-empty StreamMuxConfig", ErrConfigInvalid)
	}
	smc, config, err := parseStreamMuxConfig(cfg.StreamMuxConfig)
	if err != nil {
		return nil, err
	}
	d.setConfig(smc, config)
	return d, nil
}

// applySeed installs the optional out-of-band StreamMuxConfig carried alongside
// cpresent=1 (an RFC 3016 config=) as the retained in-band config, so a first
// AudioMuxElement with useSameStreamMux=1 reuses it. It is a no-op when no seed
// is configured or the seed does not parse, leaving haveSMC false so the
// depacketizer behaves as if no config= were present. New and Reset both call
// it; Reset re-establishes the seed after an SSRC change. Re-parsing from the
// immutable Config bytes yields a freshly allocated ASC (nil scratch), so the
// seed never shares a backing array with the in-band ASC double buffer and
// cannot be corrupted by a later in-band config parse.
func (d *Depacketizer) applySeed() {
	if len(d.cfg.StreamMuxConfig) == 0 {
		return
	}
	smc, config, err := parseStreamMuxConfig(d.cfg.StreamMuxConfig)
	if err != nil {
		return
	}
	d.setConfig(smc, config)
}

// setConfig makes a parsed StreamMuxConfig and the AudioSpecificConfig in it the
// active ones.
func (d *Depacketizer) setConfig(smc streamMuxConfig, config []byte) {
	d.smc = smc
	d.asc = config
	d.samples, d.sampleRate = asc.Parse(config)
	d.haveSMC = true
}

// AudioSpecificConfig returns the AAC AudioSpecificConfig extracted from the
// StreamMuxConfig (out-of-band at New, from an in-band config= seed at New, or
// from the first in-band packet), or nil before any config has been seen. It can
// come from an element that is not complete yet, so it belongs to a unit only after
// Depacketize has returned one. The returned slice is owned by the Depacketizer; copy
// to retain across calls.
func (d *Depacketizer) AudioSpecificConfig() []byte {
	if !d.haveSMC {
		return nil
	}
	return d.asc
}

// Reset discards the packets of an incomplete element, like DropPartial, and any
// retained in-band StreamMuxConfig learned from the stream, so a following packet
// must re-carry the config. The caller invokes it on an SSRC change. It does not
// clear an out-of-band config supplied at New, and it re-establishes an in-band
// config= seed (see applySeed) so a stream that only ever sends useSameStreamMux=1
// keeps decoding across SSRC changes.
func (d *Depacketizer) Reset() {
	d.DropPartial()
	if !d.cfg.MuxConfigPresent {
		return
	}
	d.haveSMC = false
	d.smc = streamMuxConfig{}
	// Keep the larger of the two ASC buffers as scratch so a config
	// re-announced after an SSRC reset need not reallocate. AudioSpecificConfig
	// gates on haveSMC, so the retained bytes stay invisible until the next
	// in-band config replaces them.
	if cap(d.asc) > cap(d.ascBuf) {
		d.ascBuf = d.asc
	}
	d.asc = nil
	d.samples, d.sampleRate = 0, 0
	// Re-establish the config= seed (if any) so a camera that only ever sends
	// useSameStreamMux=1 keeps decoding after an SSRC change. Without a seed
	// this is a no-op and the next packet must re-carry the config as before.
	d.applySeed()
}

// DropPartial discards the packets of an incomplete element but keeps the
// StreamMuxConfig. The caller invokes it ahead of every packet that does not directly
// follow the one before it: packets are missing, this one is repeated or late, or the
// sequence numbers start over. See Depacketize for how the next payload is read.
func (d *Depacketizer) DropPartial() {
	d.frag, d.afterLoss = d.frag[:0], true
}
