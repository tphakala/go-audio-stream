// Package opustoc reads the length of an Opus packet from its table-of-contents
// byte (RFC 6716 section 3.1). It never decodes, and it has no dependencies
// beyond the standard library.
package opustoc

// Rate is the clock Samples counts in. Opus over RTP always runs at 48 kHz,
// whatever the sampling rate or channel count of the signal (RFC 7587 section 4.1).
const Rate = 48000

// maxSamples is the longest legal packet, 120 ms (RFC 6716 section 3.2.5).
const maxSamples = Rate * 120 / 1000

// Samples returns how many 48 kHz samples per channel the packet covers, or 0
// when it is empty or its frame count is not legal. Such a packet must not be
// decoded (RFC 6716 section 3.4), so it covers no media.
func Samples(packet []byte) int {
	if len(packet) == 0 {
		return 0
	}
	n := frameSamples(packet[0] >> 3)
	switch packet[0] & 0x3 {
	case 0:
	case 1, 2:
		n *= 2
	default:
		if len(packet) < 2 {
			return 0
		}
		n *= int(packet[1] & 0x3f)
	}
	if n > maxSamples {
		return 0
	}
	return n
}

// frameSamples returns the length of one frame for a 5-bit configuration number
// (RFC 6716 table 2).
func frameSamples(config byte) int {
	switch {
	case config < 12: // SILK: 10, 20, 40, 60 ms
		return [4]int{480, 960, 1920, 2880}[config&0x3]
	case config < 16: // hybrid: 10, 20 ms
		return 480 << (config & 0x1)
	default: // CELT: 2.5, 5, 10, 20 ms
		return 120 << (config & 0x3)
	}
}
