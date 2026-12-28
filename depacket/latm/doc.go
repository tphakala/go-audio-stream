// Package latm depacketizes AAC access units from RTP MP4A-LATM payloads
// (RFC 3016 / RFC 6416, ISO/IEC 14496-3 LATM): the out-of-band and in-band
// StreamMuxConfig cases, single or multiple subframes per AudioMuxElement, and an
// AudioMuxElement split over several packets (RFC 6416 section 6.3). The StreamMuxConfig has to use
// audioMuxVersion 0, as the known senders do, with one program and one layer of AAC or
// HE-AAC; New and Depacketize reject any other with ErrUnsupportedMux or
// ErrUnsupportedASC. Other data in an element is skipped.
//
// The package produces access units (raw AAC bytes) with the length of each in
// samples, plus the AudioSpecificConfig extracted from the StreamMuxConfig. It
// never constructs an audiostream.Frame and knows nothing about RTP clocks or
// presentation timestamps: the caller owns those and turns the lengths into
// ticks. A single Depacketizer carries the retained StreamMuxConfig and an incomplete
// element for one RTP stream and is not safe for concurrent use.
package latm
