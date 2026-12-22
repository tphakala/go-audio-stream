// Package aac depacketizes AAC from RTP MPEG4-GENERIC payloads
// (RFC 3640, mode AAC-hbr): AU-header parsing, multiple AUs per packet
// and fragmented AU reassembly.
//
// The package produces access units (raw codec bytes). It never constructs
// an audiostream.Frame and knows nothing about time: how long an access unit
// lasts is in the AudioSpecificConfig, which the AU headers do not carry, so
// the caller places the units of a packet. A single Depacketizer carries the reassembly state for one RTP
// stream and is not safe for concurrent use.
package aac
