package aac

import (
	"errors"
	"fmt"
)

// Caps on a single packet. All payload is untrusted; these bounds keep a
// hostile packet from exhausting memory or CPU.
const (
	// MaxAUsPerPacket is the largest number of access-unit headers this
	// package parses from one RTP packet. A packet declaring more yields
	// ErrTruncatedHeader.
	MaxAUsPerPacket = 512
	// MaxFragmentSize is the largest access unit, in bytes, that the
	// fragment reassembler will buffer across packets. A declared or
	// accumulated size beyond this yields ErrFragmentOverflow.
	MaxFragmentSize = 64 * 1024
)

// Sentinel errors. Depacketize and New return one of these (never any
// other error value) and never panic.
var (
	// ErrConfigInvalid is returned by New when a Config field is zero,
	// negative, or beyond its supported range.
	ErrConfigInvalid = errors.New("aac: invalid config")
	// ErrTruncatedHeader is returned when the AU-headers section is
	// shorter than the declared AU-headers-length, the length is zero,
	// the declared bit count does not divide into whole AU-headers, or
	// the packet declares more than MaxAUsPerPacket headers.
	ErrTruncatedHeader = errors.New("aac: truncated or inconsistent AU headers")
	// ErrAUSizeOverflow is returned when an AU-size field points beyond
	// the access-unit data present in a packet that claims to be
	// complete (marker set, or a multi-AU packet), or when fragment
	// reassembly ends with a byte count that does not match the size the
	// first fragment declared: a fragment marked final that is short, or
	// the declared size exhausted with no final marker.
	ErrAUSizeOverflow = errors.New("aac: AU size exceeds available payload")
	// ErrFragmentOverflow is returned when a fragmented access unit's
	// declared or accumulated size exceeds MaxFragmentSize, or when the
	// accumulated fragment bytes exceed the size declared by the first
	// fragment.
	ErrFragmentOverflow = errors.New("aac: fragment reassembly overflow")
	// ErrInterleavingUnsupported is returned when a non-first AU-header
	// carries a non-zero AU-Index-delta, signaling interleaved access
	// units, which this package does not reorder.
	ErrInterleavingUnsupported = errors.New("aac: interleaved access units unsupported")
)

// Config holds the RFC 3640 MPEG4-GENERIC AU-header field widths for mode
// AAC-hbr. The caller maps these from its SDP fmtp parameters (see
// sdp.AACParams). The common AAC-hbr case is SizeLength=13, IndexLength=3,
// IndexDeltaLength=3, but New honors whatever valid values it is given.
type Config struct {
	// SizeLength is the AU-size field width in bits (AAC-hbr: 13).
	SizeLength int
	// IndexLength is the AU-Index field width in bits for the first
	// AU-header in a packet (AAC-hbr: 3).
	IndexLength int
	// IndexDeltaLength is the AU-Index-delta field width in bits for
	// every non-first AU-header in a packet (AAC-hbr: 3).
	IndexDeltaLength int
}

// Depacketizer turns RFC 3640 AAC-hbr RTP payloads into access units. It
// carries the reassembly state for access units fragmented across
// packets, so a single Depacketizer instance serves one RTP stream and is
// not safe for concurrent use.
type Depacketizer struct {
	cfg           Config
	frag          []byte
	fragActive    bool
	fragTotalSize int
	aus           [][]byte   // reused scratch across calls
	headers       []auHeader // reused scratch; never escapes Depacketize
}

// New validates cfg and returns a Depacketizer. It returns ErrConfigInvalid
// (wrapped with the offending field) when SizeLength is not in 1..31,
// IndexLength or IndexDeltaLength is not in 0..32, or a single AU-header
// (SizeLength+IndexLength or SizeLength+IndexDeltaLength) would exceed 64
// bits.
//
// SizeLength caps at 31 rather than 32 so a decoded AU-size always fits a
// non-negative platform int, including where int is 32 bits: a 32-bit size
// field can set the sign bit and yield a negative size, which the bounds
// checks in Depacketize are not built to catch. Real AAC-hbr uses 13.
func New(cfg Config) (*Depacketizer, error) {
	switch {
	case cfg.SizeLength < 1 || cfg.SizeLength > 31:
		return nil, fmt.Errorf("%w: SizeLength %d not in 1..31", ErrConfigInvalid, cfg.SizeLength)
	case cfg.IndexLength < 0 || cfg.IndexLength > 32:
		return nil, fmt.Errorf("%w: IndexLength %d not in 0..32", ErrConfigInvalid, cfg.IndexLength)
	case cfg.IndexDeltaLength < 0 || cfg.IndexDeltaLength > 32:
		return nil, fmt.Errorf("%w: IndexDeltaLength %d not in 0..32", ErrConfigInvalid, cfg.IndexDeltaLength)
	case cfg.SizeLength+cfg.IndexLength > 64:
		return nil, fmt.Errorf("%w: SizeLength+IndexLength %d exceeds 64", ErrConfigInvalid, cfg.SizeLength+cfg.IndexLength)
	case cfg.SizeLength+cfg.IndexDeltaLength > 64:
		return nil, fmt.Errorf("%w: SizeLength+IndexDeltaLength %d exceeds 64", ErrConfigInvalid, cfg.SizeLength+cfg.IndexDeltaLength)
	}
	return &Depacketizer{cfg: cfg}, nil
}

// Reset discards any partial fragment reassembly state. The caller
// invokes it ahead of every packet that does not directly follow the one
// before it (after a loss, or when it is repeated or late), and on an SSRC
// change, so such a fragment cannot corrupt an access unit.
func (d *Depacketizer) Reset() {
	d.fragActive = false
	d.fragTotalSize = 0
	d.frag = d.frag[:0]
}
