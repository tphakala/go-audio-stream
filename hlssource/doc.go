// Package hlssource pulls audio off an HLS (HTTP Live Streaming) endpoint and
// delivers it as timestamped AAC access units, satisfying the same
// audiostream.Source contract as the rtsp, httpsource and udpsource clients.
//
// Open fetches an m3u8 playlist, resolves a master (multivariant) playlist to a
// media playlist, downloads segments in media-sequence order, demuxes the AAC
// access units out of the segments (from an MPEG-TS elementary stream, or from
// fMP4/CMAF fragments announced by EXT-X-MAP), and delivers each access unit
// to Config.OnFrame on a single reader goroutine. A VOD playlist (one carrying
// EXT-X-ENDLIST) is played to its end, after which Wait returns ErrStreamEnded; a
// live playlist is reloaded on the RFC 8216 cadence (one target duration after a
// reload that produced new segments, half that after one that did not) until
// Close, the read-idle watchdog or a failure ends it. A callback that calls
// runtime.Goexit, as t.FailNow does, ends either with audiostream.ErrCallbackExit.
//
// Like the other sources, this package depacketizes and reports; it never decodes.
// A delivered frame carries one AAC access unit (KindCompressed) plus the
// AudioSpecificConfig on Format().Codec, so a consumer decodes an HLS AAC track
// exactly as it would an RTSP or httpsource AAC track. Frame.PTS is accumulated
// from each access unit's duration (the ADTS frame duration for MPEG-TS, the
// timescale-derived fMP4 sample duration for CMAF), so it is monotonic from zero;
// the container timestamp is not used (the MPEG-TS PES timestamp and the fMP4 tfdt
// are both ignored) and Frame.RTPTime is 0. Frame.ReceivedAt is when the segment
// that completed the access unit was read: an MPEG-TS access unit can be held back
// until more data or the end of its run confirms it, and is then delivered later
// than that. A segment skipped by EXT-X-GAP advances the clock by its declared
// duration and is reported on the next delivered frame, as one segment in
// Frame.SeqGap and as that duration in Frame.MediaGap. Segments dropped when the client falls behind the live window
// are reported as Frame.SeqGap only, and the clock does not advance over them:
// they are no longer in the playlist, so their durations are unknown. Gap
// segments before the first playable segment are skipped at Open: the clock does
// not advance over them and they are not reported.
//
// Scope. This source demuxes AAC in an MPEG-TS segment and AAC in an fMP4/CMAF
// segment (an EXT-X-MAP initialization segment plus .m4s fragments), the two
// dominant audio-on-the-wire forms for HLS. It follows CDN redirects and supports
// media and master playlists, live and VOD. The fMP4 path selects the audio track
// by its 'soun' handler and mp4a sample entry, so a multiplexed audio+video
// fragment feeds only the audio samples. Out of scope: encrypted or DRM content
// (EXT-X-KEY, or an encrypted fMP4 sample entry), byte-range segments and
// byte-range EXT-X-MAP (EXT-X-BYTERANGE), a stream that switches container
// mid-stream by adding or dropping EXT-X-MAP, video, non-AAC audio (MP3 or LATM
// in TS, a non-AAC fMP4 sample entry), adaptive bitrate switching, and Digest
// authentication. An unsupported container or EXT-X-KEY (playlist-level)
// encryption fails Open with ErrUnsupportedPlaylist; an encrypted or non-AAC fMP4
// sample entry fails with ErrUnsupportedCodec; a first segment carrying no audio at
// all (video-only) fails Open with ErrMalformedSegment. Later on such an MPEG-TS
// segment delivers nothing and is no error, so a stream that turns to video only, or to
// audio that is not AAC, MP3 or LATM, stays silent. One that turns to MP3 or LATM ends
// with ErrUnsupportedCodec, whose comment says which PMT counts.
//
// Changing initialization segment. A live fMP4 playlist that scrolls in a new
// EXT-X-MAP keeps playing: the replacement init segment is fetched, the demuxer
// is rebuilt from it, and the media clock continues unbroken (fMP4 fragments
// carry whole samples, so no framer state is lost across the swap). When the new
// init carries a different AudioSpecificConfig, that is a real codec change, and
// it is reported through Config.OnCodecUpdate before the first access unit
// demuxed under the new configuration reaches OnFrame; an init republished with
// the same configuration reports nothing. Format().Codec is fixed at Open and
// does not follow these updates, so a consumer that must track the live
// configuration reads it from OnCodecUpdate. Registering that callback is what
// opts a consumer into playing through a configuration change: without it there
// is no channel for the new configuration, so such a change ends the stream with
// ErrUnsupportedPlaylist rather than decoding on with a stale one.
//
// The read-idle watchdog (Config.ReadIdle) answers "does the server still
// deliver", with or without audio: it is stamped on every successful playlist,
// initialization-segment, or segment body read, and time spent inside a callback does
// not count.
// For a live stream it must exceed the playlist target duration, since the
// client is intentionally idle between reloads. Playlist and segment bodies are
// bounded by Config.MaxPlaylistBytes and Config.MaxSegmentBytes so an untrusted
// endpoint cannot force an unbounded read, and MaxSegmentsPerPlaylist caps how
// many segments one playlist may declare, bounding the fetches one parsed
// playlist can command rather than only each individual read. A live stream
// reloads indefinitely, so that is a per-reload bound, not a bound on the whole
// session.
package hlssource
