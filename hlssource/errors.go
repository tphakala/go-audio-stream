package hlssource

import (
	"errors"
	"strconv"
)

// Package-typed open-phase and terminal causes, matched with errors.Is against
// these sentinels. The taxonomy mirrors httpsource where the meaning is the
// same, so a consumer that already handles the HTTP source recognizes the
// shared cases. Terminal read-idle and local-close causes are the shared
// audiostream.ErrReadTimeout and audiostream.ErrClosed, not redefined here.
var (
	// ErrInvalidURL reports a Config.URL that is empty, unparseable, carries a
	// scheme other than http or https, is missing a host, has an out-of-range
	// port, or embeds credentials containing CR, LF or NUL. Open-phase.
	ErrInvalidURL = errors.New("hlssource: invalid URL")
	// ErrConnectionClosed wraps the underlying cause when a playlist or segment
	// download was lost unexpectedly (a reset or a truncated body), or when a
	// request failed for a reason that is not a timeout, a caller cancellation,
	// or a bad status.
	ErrConnectionClosed = errors.New("hlssource: connection closed")
	// ErrRequestTimeout ends the open phase when a request did not complete
	// within Config.Timeout. It is the open-phase counterpart to
	// audiostream.ErrReadTimeout, which covers the read-idle watchdog.
	ErrRequestTimeout = errors.New("hlssource: request timeout")
	// ErrStreamEnded is the terminal cause for an orderly end of stream: a VOD
	// playlist (EXT-X-ENDLIST) whose segments have all been delivered.
	ErrStreamEnded = errors.New("hlssource: stream ended")
	// ErrBadStatus is the sentinel a *StatusError matches under errors.Is, so a
	// caller can test for a non-success response without recovering the code. It
	// covers a non-200 response that is not a 3xx redirect the client followed.
	ErrBadStatus = errors.New("hlssource: non-success response status")
	// ErrMalformedPlaylist reports a body that is not a valid m3u8 playlist: a
	// missing #EXTM3U header, a media playlist with no target duration, an
	// unparseable EXTINF, a segment URI with no preceding EXTINF, or a body that
	// is neither a media nor a master playlist. It is also the terminal cause for
	// a well-formed VOD playlist (EXT-X-ENDLIST) that carries no playable segment:
	// unlike the live all-gap case (ErrNoPlayableSegment), a finished playlist can
	// never gain one, so it is reported as a permanent-shaped cause rather than a
	// retryable one.
	ErrMalformedPlaylist = errors.New("hlssource: malformed playlist")
	// ErrNoPlayableSegment reports a well-formed LIVE media playlist (no
	// EXT-X-ENDLIST) that currently carries no playable (non-EXT-X-GAP) segment.
	// RFC 8216 permits a live playlist to mark all of its present segments
	// EXT-X-GAP when the media is temporarily unavailable, and a later reload can
	// bring playable segments, so this is an open-phase transient rather than a
	// permanent defect. It is kept distinct from ErrMalformedPlaylist (a
	// structurally broken body) so that a consumer that treats malformed bodies as
	// permanent in its own Config.Retryable does not abandon a recoverable all-gap
	// live stream. A VOD playlist (EXT-X-ENDLIST) with no playable segment
	// is terminal, not transient, and reports ErrMalformedPlaylist instead: no
	// reload will ever add a segment, so it must not be retried forever.
	ErrNoPlayableSegment = errors.New("hlssource: playlist has no playable segment")
	// ErrUnsupportedPlaylist reports a valid playlist this source will not play:
	// encrypted content (EXT-X-KEY with a method other than NONE), a byte-range
	// segment or byte-range fMP4 initialization segment (EXT-X-BYTERANGE, or
	// EXT-X-MAP with BYTERANGE), a stream that switches container mid-stream by
	// adding or dropping EXT-X-MAP (MPEG-TS to fMP4 or back), a master playlist
	// with no audio-bearing option, or a media playlist declaring more than
	// MaxSegmentsPerPlaylist segments (well-formed but refused as a structural
	// bound on untrusted input). An EXT-X-MAP that is REPLACED mid-stream by
	// another fMP4 initialization segment is played, not refused: the demuxer is
	// rebuilt from the new init and a changed AudioSpecificConfig is reported
	// through Config.OnCodecUpdate. The one exception is a replacement whose
	// AudioSpecificConfig differs when no Config.OnCodecUpdate is registered:
	// with no way to deliver the new configuration, the stream ends here rather
	// than decode on with a stale one.
	ErrUnsupportedPlaylist = errors.New("hlssource: unsupported playlist")
	// ErrMalformedSegment reports a segment whose container structure could not be
	// parsed: for MPEG-TS, no 0x47 sync, or, in the first segment, no PAT or PMT, no
	// audio PID, or no ADTS access unit in the elementary stream; for fMP4, no audio
	// track, a missing AudioSpecificConfig, or a malformed ISO BMFF box.
	ErrMalformedSegment = errors.New("hlssource: malformed segment")
	// ErrUnsupportedCodec reports a segment whose audio is not AAC (the only audio
	// this source demuxes today): an MP3 or LATM stream_type in an MPEG-TS
	// PMT, or an encrypted or non-AAC sample entry in an fMP4 track. Once a PMT has
	// named AAC audio, one that names MP3 or LATM instead counts if it is the second one
	// in a row without an access unit in between. After lost segments or an
	// EXT-X-DISCONTINUITY a single one counts, until a PMT names AAC again.
	ErrUnsupportedCodec = errors.New("hlssource: unsupported audio codec")
	// ErrPlaylistTooLarge reports a playlist body exceeding Config.MaxPlaylistBytes.
	ErrPlaylistTooLarge = errors.New("hlssource: playlist exceeds size limit")
	// ErrSegmentTooLarge reports a segment body exceeding Config.MaxSegmentBytes.
	ErrSegmentTooLarge = errors.New("hlssource: segment exceeds size limit")
)

// Permanent causes and supervisor retry policy.
//
// ErrUnsupportedPlaylist, ErrUnsupportedCodec and ErrPlaylistTooLarge report
// conditions that the next attempt normally finds again: an encrypted,
// container-switching, or over-cap playlist, or non-AAC audio. On a live stream they
// can still be temporary, because the playlist changes: an insert that is encrypted or
// has other audio, a change of container or configuration, a playlist over the cap that
// the origin trims later, or a damaged PMT where a single one counts (see
// ErrUnsupportedCodec).
//
// ErrMalformedPlaylist signals a structurally broken body (a missing #EXTM3U
// header, no target duration, an unparseable EXTINF, and the like), and also a
// completed VOD playlist (EXT-X-ENDLIST) that carries no playable segment, which
// no reload can ever fix. The body of a live playlist can be broken for a moment only,
// such as when it is read while the origin rewrites it, so a consumer that classifies
// this error as permanent in its own Config.Retryable gives up on that too. The
// well-formed live playlist whose segments are all currently EXT-X-GAP ("no
// playable segment") is reported as the distinct ErrNoPlayableSegment, which RFC
// 8216 permits and a later reload can recover, so it must stay retryable: it is
// deliberately excluded from any permanent set. The segment-level causes
// ErrMalformedSegment and ErrSegmentTooLarge are excluded for the same reason: a
// single malformed or oversized segment can be a transient origin hiccup a
// reconnect and fresh playlist recover from.
//
// supervisor.DefaultRetryable does not recognize these package-typed causes (its
// terminal set is the root sentinels context.Canceled, context.DeadlineExceeded,
// audiostream.ErrClosed, audiostream.ErrCallbackExit and
// audiostream.ErrRedirect), so a Client wrapped in a supervisor under the default
// policy reconnects forever on a permanently broken origin, one capped-backoff
// attempt after another, rather than settling into StateFailed. A consumer that
// supervises this source and wants a permanent failure to be terminal should supply
// its own supervisor Config.Retryable returning false for ErrUnsupportedPlaylist,
// ErrUnsupportedCodec and ErrPlaylistTooLarge, composed with the default's root
// sentinels. On a live stream it then gives up on a temporary one too. The policy is
// left to the consumer rather than pushed into supervisor on purpose: supervisor
// depends only on the root audiostream package, not on any concrete source, so it
// cannot import these sentinels without inverting that dependency.

// StatusError reports a non-success HTTP status. It matches errors.Is against
// ErrBadStatus; use errors.As to recover the Code and Status.
type StatusError struct {
	// Code is the numeric HTTP status (for example 404).
	Code int
	// Status is the server's full status line ("404 Not Found"), "" when the
	// transport did not provide one.
	Status string
}

// Error satisfies error.
func (e *StatusError) Error() string {
	if e.Status == "" {
		return "hlssource: unexpected status " + strconv.Itoa(e.Code)
	}
	return "hlssource: unexpected status " + e.Status
}

// Is reports whether target is ErrBadStatus, so any *StatusError matches
// errors.Is(err, ErrBadStatus).
func (e *StatusError) Is(target error) bool {
	return target == ErrBadStatus
}
