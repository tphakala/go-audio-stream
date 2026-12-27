// Package udpsource is a raw UDP audio source for go-audio-stream. It binds one
// UDP socket and delivers frames to Config.OnFrame on a reader goroutine, the
// same frame shape the rtsp and httpsource clients deliver. A Client satisfies
// audiostream.Source, so a supervisor can drive its lifecycle and read its
// statistics and identity without importing this package. It fills the gap where
// a sender pushes RTP or raw audio directly over UDP with no RTSP session.
//
// Two ingest modes are supported. ModeRTP treats each datagram as one RTP
// packet: it is parsed and its sequence continuity tracked (gaps, duplicates,
// SSRC changes, timestamp unwrap) through the shared rtsp/rtp primitives, then
// its payload is depacketized according to the configured payload type. Because
// there is no SDP, the caller supplies the payload type and its codec, clock
// rate, and channel count in Config. G.711 (companded to s16le), L16
// (byte-swapped from big-endian to s16le), Opus (delivered as a compressed
// packet), AAC (RFC 3640 AAC-hbr, delivered as one CodecAAC access unit per
// frame, still compressed since the library does not decode), and FLAC (raw
// frames reassembled across packets and delivered compressed) are framed by
// reusing the library's existing depacketizers; an unrecognized codec is passed
// through opaquely. Because a raw RTP stream carries no SDP fmtp, the AAC-hbr
// AU-header widths and the AudioSpecificConfig come from Config.AAC. ModePCM
// treats each datagram as interleaved 16-bit PCM at the configured rate and
// channel count, delivering the whole-sample-frame prefix and byte-swapping a
// big-endian source to s16le.
//
// The frame's PTS comes from the RTP timestamp (ModeRTP) or a running sample count
// (ModePCM), through the same overflow-safe math the other sources use. When the
// clock of an RTP sender steps back, PTS normally goes on from the last packet
// with the sender's own spacing. PTS follows a small step back, which looks like
// jitter: up to about half a second when the packets are close together, more when
// they are far apart. A step back of more than half the 32-bit timestamp range
// looks like a jump forward, and a new SSRC starts PTS over at 0. A silence, a
// loss or a bad timestamp around a step, or an unusual decode order of video, can
// be misread, and PTS can then go back or stay off for good.
//
// When the sender starts its sequence numbers over without a new SSRC, two packets
// in a row with the new numbers show it. The first one is dropped and counts in
// TrackStats.Duplicates, delivery goes on with the second, and the restart adds
// nothing to SeqGap. That needs numbers that start over more than 100 and less than
// about 32768 back. When they start over at most 100 back, the packets are dropped
// as duplicates or late until the numbers have passed the old highest one. With
// Config.Reorder, while a packet is missing, numbers that start over up to 228 back
// can look late as well. From about 32768 back on it looks like a jump forward
// instead: PTS goes on, and SeqGap reports packets that were never lost.
//
// ModeRTP also reports the packet's RTPTime, SeqGap from sequence-number
// tracking, and MediaGap from comparing the RTP timestamps with the length of
// the frames. MediaGap is measured for L16, G.711, G.726 and Opus on its 48000
// Hz clock. It is also measured for AAC, when this library can read the frame
// length from the AudioSpecificConfig and the sampling rate in it fits the RTP
// clock, and for FLAC with a fixed block size, when the frame header or
// STREAMINFO names the rate. Some senders declare a frame length for these that
// is wrong, so MediaGap stays 0 until the timestamps have agreed with it for
// about a second. That starts over when the length changes, or when at least
// every second packet begins with a gap for a while, and media missing in the
// meantime is not reported later. It is always 0 for an opaque payload. A
// sender that stalls and then sends the backlog under one late timestamp is
// reported as a gap, although no media is missing: when the backlog arrives, it
// looks exactly like one. A ModePCM datagram carries no timestamp or sequence
// number, so all three are 0. The presentation-time-per-frame and payload kind
// (from AudioFormat, via PayloadKindFor) let a consumer treat frames uniformly
// across sources.
//
// A read-idle watchdog (Config.ReadIdle) ends the stream with
// audiostream.ErrReadTimeout when no accepted datagram arrives on
// Config.ListenAddr within the window; RTCP on a separate port does not count. It
// is implemented with a per-read socket deadline, so there is no separate
// watchdog goroutine. An optional Config.SourceIP restricts accepted
// datagrams to one sender IP, and traffic from any other address does not keep
// the stream alive; by default any sender on the bound port is accepted.
//
// Scope: this version frames G.711, G.726, L16, Opus, AAC, and FLAC over raw RTP
// and raw s16 PCM datagrams. By default an out-of-order datagram is dropped and
// surfaces only as a sequence gap, not delivered late for the consumer to reorder.
// That loss is non-corrupting: G.711, L16, and Opus each carry a self-contained
// payload with its own timestamp, so a dropped datagram is a dropped frame, not a
// desynchronized stream; AAC access units and FLAC frames may span several
// datagrams, but a gap or SSRC change drops any partial reassembly and carries the
// discontinuity onto the next delivered frame's SeqGap, so a lost fragment costs
// only its access unit or frame rather than corrupting the next one.
// Config.Reorder opts into resequencing through the shared rtsp/rtp.Reorderer, so
// a late-but-in-window datagram is recovered and delivered in sequence order at
// the cost of a bounded latency and one heap copy per datagram. RTCP is opt-in:
// Config.RTCPListenAddr binds a second socket for RTCP on a separate port, and
// Config.RTCPMux demultiplexes RTCP off the media socket (RFC 5761), so a received
// Sender Report populates TrackStats.SenderClock (the RTP-to-wall-clock
// correspondence). RTCP is advisory and never affects media delivery; with neither
// set (the default) there is no RTCP handling and TrackStats.SenderClock stays
// invalid.
//
// Open binds the socket and returns an already-receiving source. Its ctx bounds
// only the bind and does not end the stream afterward; Close does. A Client
// holds a socket and a goroutine and must be released with Close; Wait reports
// the terminal cause. Close, Stats, Info and Format are safe from any goroutine,
// including from inside OnFrame; Wait is safe from other goroutines but must not
// be called from inside OnFrame, which would deadlock the reader it waits on.
//
// Errors are matched with errors.Is against the package sentinels
// (ErrInvalidConfig, ErrUnsupportedCodec, ErrBind, ErrConnectionClosed) and the
// root package's audiostream.ErrClosed, audiostream.ErrReadTimeout and
// audiostream.ErrCallbackExit; Wait also returns the caller's ctx.Err() when its
// context cancels first. UDP is connectionless, so there is no orderly
// end-of-stream: a healthy source runs until Close or the watchdog.
package udpsource
