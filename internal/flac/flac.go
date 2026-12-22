// Package flac reads the length of a FLAC frame out of its header (RFC 9639
// section 9.1). It does not decode anything.
package flac

import "math/bits"

// Block size and sampling rate codes that store the value behind the coded
// number or in the STREAMINFO block, or that are not allowed.
const (
	size8Bit       = 6
	size16Bit      = 7
	rateStreamInfo = 0
	rateKHz        = 12
	rateHz         = 13
	rateTensHz     = 14
	rateForbidden  = 15
)

// maxBlockSize is the largest block a stream may use (RFC 9639 section 8.2). The
// header could store one more.
const maxBlockSize = 65535

// rateByCode maps the 4-bit rate code to Hz.
var rateByCode = [rateKHz]int{0, 88200, 176400, 192000, 8000, 16000, 22050, 24000, 32000, 44100, 48000, 96000}

// FrameLength returns the block size and sampling rate in the header of a FLAC
// frame (RFC 9639 section 9.1), or 0, 0 when it is not a valid one. streamRate
// is the rate in the STREAMINFO block, for a header that leaves it out; 0
// without one.
func FrameLength(frame []byte, streamRate int) (samples, rate int) {
	if len(frame) < 5 || frame[0] != 0xff || frame[1]&^1 != 0xf8 {
		return 0, 0
	}
	// The frame or sample number is coded like UTF-8, stretched to 7 bytes: the
	// leading ones of the first byte count them all, and none means a single byte.
	n := 5
	switch ones := bits.LeadingZeros8(^frame[4]); ones {
	case 0:
	case 1, 8:
		return 0, 0
	default:
		n = 4 + ones
	}
	field := func(size int) int {
		v := 0
		for range size {
			if n < len(frame) {
				v = v<<8 | int(frame[n])
			}
			n++
		}
		return v
	}
	switch code := int(frame[2] >> 4); {
	case code == 0:
		return 0, 0
	case code == 1:
		samples = 192
	case code < size8Bit:
		samples = 144 << code
	case code == size8Bit:
		samples = field(1) + 1
	case code == size16Bit:
		samples = field(2) + 1
	default:
		samples = 1 << code
	}
	code := frame[2] & 0x0f
	switch code {
	case rateStreamInfo:
		rate = streamRate
	case rateKHz:
		rate = field(1) * 1000
	case rateHz:
		rate = field(2)
	case rateTensHz:
		rate = field(2) * 10
	case rateForbidden:
		return 0, 0
	default:
		rate = rateByCode[code]
	}
	if n >= len(frame) || crc8(frame[:n]) != frame[n] {
		return 0, 0
	}
	if samples > maxBlockSize || code >= rateKHz && rate == 0 {
		return 0, 0
	}
	return samples, rate
}

// StreamInfoRate returns the sampling rate in a STREAMINFO block, 0 without one.
func StreamInfoRate(info []byte) int {
	if len(info) != 34 {
		return 0
	}
	return int(info[10])<<12 | int(info[11])<<4 | int(info[12])>>4
}

// crc8 is the checksum of a frame header: polynomial 0x07, starting at 0.
func crc8(b []byte) byte {
	var crc byte
	for _, x := range b {
		crc ^= x
		for range 8 {
			carry := crc&0x80 != 0
			crc <<= 1
			if carry {
				crc ^= 0x07
			}
		}
	}
	return crc
}
