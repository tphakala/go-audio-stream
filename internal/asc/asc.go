// Package asc reads the frame length out of an MPEG-4 AudioSpecificConfig
// (ISO/IEC 14496-3), the few bytes that describe an AAC stream to its decoder.
package asc

import "github.com/tphakala/go-audio-stream/internal/adts"

// Audio object types whose config needs its own reading. Low delay AAC has frames
// half as long as the other types, and SBR and PS put the config of the core codec
// behind the rate of the extension.
const (
	typeSBR = 5
	typeLD  = 23
	typePS  = 29
	typeELD = 39
)

// The range an explicit sampling rate has to be in, that of the rates with an
// index. Anything else is a damaged config.
const (
	minRate = 7350
	maxRate = 96000
)

// defaultSamples is the frame length nearly every sender uses.
const defaultSamples = 1024

// bitReader reads bits MSB-first. Past the end of buf it returns zeros and keeps
// counting, so the caller checks the position once, when it is done.
type bitReader struct {
	buf []byte
	pos int
}

func (r *bitReader) read(n int) int {
	v := 0
	for range n {
		v <<= 1
		if i := r.pos / 8; i < len(r.buf) {
			v |= int(r.buf[i]>>(7-r.pos%8)) & 1
		}
		r.pos++
	}
	return v
}

func (r *bitReader) objectType() int {
	if t := r.read(5); t != 31 {
		return t
	}
	return 32 + r.read(6)
}

func (r *bitReader) sampleRate() int {
	index := r.read(4)
	if index != 15 {
		return adts.SampleRate(index)
	}
	if hz := r.read(24); hz >= minRate && hz <= maxRate {
		return hz
	}
	return 0
}

// Parse returns how long one frame is: samples per channel, counted at rate. That
// is the core rate; with SBR a decoder puts out up to twice the samples at up to
// twice the rate, which lasts as long. rate is 0 when the config names no usable
// one. Without a usable config samples is 1024, the length nearly every sender
// uses.
func Parse(config []byte) (samples, rate int) {
	r := bitReader{buf: config}
	objectType := r.objectType()
	rate = r.sampleRate()
	r.read(4) // channelConfiguration
	if objectType == typeSBR || objectType == typePS {
		r.sampleRate() // of the extension
		objectType = r.objectType()
	}
	short := r.read(1) == 1 // frameLengthFlag
	if (r.pos+7)/8 > len(config) {
		return defaultSamples, 0
	}
	switch objectType {
	case 1, 2, 3, 4, 6, 7, 17:
		if short {
			return 960, rate
		}
		return defaultSamples, rate
	case typeLD, typeELD:
		if short {
			return 480, rate
		}
		return 512, rate
	default:
		return defaultSamples, 0
	}
}

// RateOn returns rate if a sender may pair it with an RTP clock of clock Hz,
// else 0: the clock is the core rate, twice that for HE-AAC, or 90000 (RFC 3016
// section 5.3).
func RateOn(clock, rate int) int {
	if clock == rate || clock == 2*rate || clock == 90000 {
		return rate
	}
	return 0
}
