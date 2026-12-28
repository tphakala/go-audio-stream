// Package rtsp implements an RTSP 1.0 client for audio ingestion from
// IP cameras and restreamers.
//
// The package is being assembled in pieces. Two layers are present.
//
// The wire layer is pure: serializing requests, parsing responses and
// server-initiated requests, framing interleaved binary data, resolving
// control URLs, answering authentication challenges, and classifying response
// status codes into typed errors. It holds no state beyond what the caller
// passes in. Its input arrives from the network and is treated as hostile, so
// sizes are capped and every parser is total.
//
// The session client is built on that layer. Dial opens a TCP (or, for rtsps,
// TLS) connection, starts a reader goroutine that owns every socket read for
// the connection's life, and probes OPTIONS to learn the keepalive method. A
// Client therefore holds a socket and a goroutine, and must be released with
// Close; Wait reports the terminal cause. Close, Stats, SessionInfo and Info
// are safe from any goroutine, including from inside OnFrame; Wait is safe from
// other goroutines but must not be called from inside OnFrame, which would
// deadlock the reader it waits on. A Client satisfies audiostream.Source, the
// root package's source-agnostic capture contract, so a supervisor can drive
// its lifecycle and read its statistics and identity without importing this
// package. Describe and Setup discover the tracks and negotiate their media
// transport, interleaved channels under TCP or a socket pair per track under
// UDP. Routing begins with the first successful Setup, not with Play: from then
// on each arriving RTP packet is routed to its track, depacketized, and passed
// to Config.OnFrame on the goroutine that read it, the connection reader under
// TCP or the track's receive goroutine under UDP. Play is what asks the server
// to start sending, and it also starts a timer goroutine that emits RTSP
// keepalives and RTCP Receiver Reports. A 401 on Describe, Setup or Play is
// answered and retried automatically; Dial's OPTIONS probe tolerates one
// instead, since it only reads the Public header.
//
// Two media transports are supported, selected by Config.Transport: RTP/AVP/TCP
// interleaved (PreferTCP, the zero value) and RTP/AVP unicast UDP, either alone
// (PreferUDP) or with transparent fallback to TCP when the first track's UDP
// SETUP is rejected (PreferUDPThenTCP). Under UDP each track owns an RTP and an
// RTCP socket and a receive goroutine that resequences datagrams through a
// Reorderer, then drains them into the same depacketize-and-deliver pipeline the
// interleaved reader uses, so OnFrame sees no difference between the two.
//
// Frame.PTS is unwrapped from the RTP clock and starts at 0 with the first packet
// (or at the origin Play's RTP-Info names), Frame.RTPTime is the packet's own
// timestamp, and Frame.SeqGap comes from sequence-number tracking. When the
// sender's clock steps back, PTS normally goes on from the last packet with the
// sender's own spacing. PTS follows a small step back, which looks like jitter: up
// to about half a second when the packets are close together, more when they are
// far apart. A step back of more than half the 32-bit timestamp range looks like a
// jump forward, and a new SSRC starts PTS over at 0. A silence, a loss or a bad
// timestamp around a step, or an unusual decode order of video, can be misread,
// and PTS can then go back or stay off for good. Over TCP, a late packet from
// before the step can get a PTS that is ahead by the whole step. The PTS of the
// frames after it is not affected, but MediaGap can miss a loss for about half a
// second.
//
// When the sender starts its sequence numbers over without a new SSRC, two packets
// in a row with the new numbers show it. Both are delivered, the first one counts in
// TrackStats.Duplicates, the restart adds nothing to SeqGap, and from the second one
// on the Receiver Reports go on with the new numbers. That needs numbers that start
// over more than 100 and less than about 32768 back. When they start over at most
// 100 back, the packets look late until the numbers have passed the old highest one:
// over UDP they are dropped until then, and over TCP they are delivered with a PTS
// that follows their own timestamps, also back. Over UDP, while a packet is missing,
// numbers that start over up to 228 back can look late as well. From about 32768
// back on it looks like a jump forward instead: PTS goes on, and SeqGap reports
// packets that were never lost.
//
// Frame.MediaGap compares the RTP timestamps with the length of the frames, so
// it is measured for L16, G.711, G.726, Opus on its 48000 Hz clock and MP3. It
// is also measured for AAC and MP4A-LATM, when this library can read the frame
// length from the AudioSpecificConfig and the sampling rate in it fits the RTP
// clock, and for FLAC with a fixed block size, when the frame header or
// STREAMINFO names the rate. Some senders declare a frame length for these that
// is wrong, so MediaGap stays 0 until the timestamps have agreed with it for
// about a second. That starts over when the length changes, or when at least
// every second packet begins with a gap for a while, and media missing in the
// meantime is not reported later. It is always 0 for tracks delivered raw. Over
// TCP a repeated packet, or one at most 100 late, is delivered too, with a
// MediaGap of 0 and without counting its length, so a consumer that plays it is
// ahead of the sender by that much. Also over TCP, the parts of a unit split over
// several packets are put together only when they arrive one directly after the
// other. A sender that stalls and then sends the backlog under one late timestamp is
// reported as a gap, although no media is missing: when the backlog arrives, it
// looks exactly like one.
//
// Several details are deliberately coarse for now, and each says so where it is
// implemented: Receiver Reports carry no jitter or fraction-lost estimate, and
// only AAC-hbr among RFC 3640's modes is depacketized.
//
// Errors are matched two ways. Test a category with errors.Is against a
// sentinel: the wire-layer and lifecycle sentinels (ErrMalformedTransport,
// ErrNotSDP, ErrAuthFailed and the rest) match directly, while the three typed
// errors this package defines match one through an Is method, ResponseError
// against ErrResponseStatus, UnauthorizedError against ErrUnauthorized, and
// StateError against ErrInvalidState. Recover a typed error's fields with
// errors.As: *ResponseError for the status Code and Reason, *UnauthorizedError
// for the raw challenges, *StateError for the rejected Method and State, and
// the root package's *audiostream.RedirectError for a 3xx Location, which also
// matches errors.Is against audiostream.ErrRedirect. The terminal causes that every
// source shares are the root package's too: audiostream.ErrClosed,
// audiostream.ErrReadTimeout, and audiostream.ErrCallbackExit when a callback ends
// its goroutine with runtime.Goexit.
package rtsp
