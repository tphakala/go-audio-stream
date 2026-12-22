// Package latm depacketizes AAC access units from RTP MP4A-LATM payloads
// (RFC 3016 / RFC 6416, ISO/IEC 14496-3 LATM): the out-of-band and in-band
// StreamMuxConfig cases, and single or multiple subframes per
// AudioMuxElement.
//
// The package produces access units (raw AAC bytes) with the length of each
// in samples, plus the AudioSpecificConfig extracted from the
// StreamMuxConfig. It never constructs an audiostream.Frame and knows
// nothing about RTP clocks or presentation timestamps: the caller owns those
// and turns the lengths into ticks. A single Depacketizer carries the retained StreamMuxConfig for
// one RTP stream and is not safe for concurrent use.
package latm
