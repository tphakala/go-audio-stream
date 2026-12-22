package hlssource

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxSegmentsPerPlaylist is the largest number of media segments this package
// will parse from one playlist. A playlist declaring more yields
// ErrUnsupportedPlaylist: it is well-formed HLS this source refuses, not a body
// that failed to parse.
//
// Config.MaxPlaylistBytes bounds the playlist body and Config.MaxSegmentBytes
// bounds each segment fetch, but neither bounds how many segments one body may
// declare, and each declared segment costs the client up to two bounded GETs
// (its own body, plus a per-segment EXT-X-MAP initialization segment whenever
// the playlist names a new one). A body packed with pathologically small entries
// therefore commands work proportional to a count nothing bounds. This cap
// bounds that count.
//
// The bound is per playlist PARSE, not per session: a live stream reloads
// indefinitely, so a hostile origin can serve a fresh capped playlist on every
// reload. Bounding the per-reload amplification is the achievable property here,
// and the read-idle watchdog plus the caller's own supervisor policy are what
// bound the session.
//
// The value is a power of two set comfortably above every legitimate shape and
// below what the byte cap admits for adversarially small entries, rather than a
// figure derived from any single entry size. At the default 4 MiB body cap the
// byte cap is what actually binds for real content, so this one never fires: a
// typical CDN entry of about 38 bytes allows about 110376 entries in 4 MiB, and
// a long-URI entry of about 110 bytes allows about 38130. The adversarial
// minimal entry is "#EXTINF:0,\n" plus "a\n", 13 bytes, which allows about
// 322638 entries in 4 MiB, and that is the shape this cap exists to stop. Note
// the "byte cap binds first" property holds at the default; a caller that raises
// MaxPlaylistBytes for a large archive can reach this cap instead, and it is a
// constant they cannot raise with it.
//
// Every legitimate shape clears it, including the ones that are not sliding
// windows and so grow without ever dropping entries: an EXT-X-PLAYLIST-TYPE:EVENT
// playlist grows monotonically, and a full VOD or DVR archive lists the whole
// stream. A 24 hour archive is 86400 segments at a 1 second target duration and
// 43200 at 2 seconds, and 7 days at 6 seconds is 100800, all below the cap. An
// earlier, smaller value refused exactly these EVENT and full-archive shapes,
// which is why the bound sits here and not lower.
//
// Only segments are capped, not the variants or audio renditions of a master
// playlist (which also grow unbounded as they are parsed). The reason is the
// fetch asymmetry alone: selectMediaURL fetches exactly one variant however many
// are declared, so an oversized master drives no amplification, while each
// segment can cost up to two bounded GETs. Their memory is bounded only in the
// same weak per-record way this comment calls insufficient for segments, so that
// is deliberately not offered as the justification.
//
// It is a structural sanity bound on untrusted input rather than a tuning knob,
// so it is a constant rather than a Config field, matching MaxAUsPerPacket in
// depacket/aac. It is exported (unlike the file's sibling structural bound
// maxPlaylistSeconds) so a caller can name the limit it is bounded by.
const MaxSegmentsPerPlaylist = 131072

// mediaSegment is one entry in a media playlist: a resolved absolute URI, its
// declared duration, its absolute media sequence number, and the boundary flags
// the reload state machine and the demuxer key off.
type mediaSegment struct {
	// The two string fields lead so the pointer-bearing prefix the GC must scan
	// covers only these 32 bytes; the scalar and bool fields that follow hold no
	// pointers. The fields are otherwise independent, so the order is layout, not
	// meaning.

	// uri is the segment's absolute URL, resolved against the playlist URL.
	uri string
	// initURI is the absolute URL of the EXT-X-MAP initialization segment in
	// effect for this segment, or "" for a plain MPEG-TS segment. A non-empty
	// value marks the segment as fMP4 (CMAF): the client fetches this init
	// segment once to build the fMP4 demuxer. The map is sticky, so every segment
	// after an EXT-X-MAP carries it until another EXT-X-MAP changes it.
	initURI string
	// seq is the absolute media sequence number: EXT-X-MEDIA-SEQUENCE plus the
	// segment's index in the playlist. It identifies a segment across reloads so
	// an already-delivered one is not fetched twice.
	seq uint64
	// duration is the EXTINF duration, by which a skipped (gap) segment advances
	// the media clock and which it reports as Frame.MediaGap.
	duration time.Duration
	// discontinuity is true when EXT-X-DISCONTINUITY preceded this segment: the
	// demuxer resets its continuity domain before this segment.
	discontinuity bool
	// gap is true when EXT-X-GAP marked this segment: it is intentionally absent
	// and must not be fetched. The media clock advances by duration and the loss
	// is signalled to the consumer.
	gap bool
}

// mediaPlaylist is a parsed media playlist (a list of segments).
type mediaPlaylist struct {
	version               int
	targetDuration        time.Duration
	mediaSequence         uint64
	discontinuitySequence uint64
	endList               bool
	segments              []mediaSegment
}

// variant is one EXT-X-STREAM-INF entry in a master playlist.
type variant struct {
	uri        string
	bandwidth  int
	audioGroup string // AUDIO="group" attribute; "" when the audio is muxed in the variant
}

// rendition is one EXT-X-MEDIA TYPE=AUDIO entry in a master playlist. A rendition
// with an empty uri means the audio is muxed into the variant that references the
// group, not served separately.
type rendition struct {
	uri       string
	groupID   string
	isDefault bool
}

// masterPlaylist is a parsed master (multivariant) playlist.
type masterPlaylist struct {
	variants []variant
	audio    []rendition
}

// parsePlaylist parses an m3u8 body into either a media or a master playlist, with
// all URIs resolved to absolute form against base. Exactly one of the returned
// pointers is non-nil on success. It returns ErrMalformedPlaylist for a body that
// is not a valid playlist and ErrUnsupportedPlaylist for a valid playlist this
// source will not play (encryption, a byte-range segment or byte-range fMP4 init
// segment, a mid-stream container switch, or more than MaxSegmentsPerPlaylist
// segments). A plain EXT-X-MAP fMP4 initialization segment is supported, not
// refused.
func parsePlaylist(body []byte, base *url.URL) (*mediaPlaylist, *masterPlaylist, error) {
	lines := splitLines(string(body))
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "#EXTM3U" {
		return nil, nil, fmt.Errorf("%w: missing #EXTM3U header", ErrMalformedPlaylist)
	}
	p := playlistParser{base: base}
	for _, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			if err := p.handleURI(line); err != nil {
				return nil, nil, err
			}
			continue
		}
		tag, attr, _ := strings.Cut(line, ":")
		if err := p.handleTag(tag, attr); err != nil {
			return nil, nil, err
		}
	}
	return p.result()
}

// playlistParser accumulates parse state across the lines of one playlist. It
// splits the tag dispatch out of parsePlaylist so neither function carries the
// whole grammar's branching.
type playlistParser struct {
	base     *url.URL
	media    mediaPlaylist
	master   masterPlaylist
	isMedia  bool
	isMaster bool
	haveTgt  bool

	// Pending state carried onto the next segment or variant URI line.
	pendExtinf  bool
	pendDur     time.Duration
	pendDisc    bool
	pendGap     bool
	pendVariant *variant

	// curInitURI is the EXT-X-MAP initialization segment URI currently in effect.
	// It is sticky: set by an EXT-X-MAP tag and applied to every following segment
	// until another EXT-X-MAP changes it.
	curInitURI string
}

// handleURI resolves a URI line against the pending variant (master) or the
// pending EXTINF (media). A URI with neither is malformed.
func (p *playlistParser) handleURI(line string) error {
	switch {
	case p.pendVariant != nil:
		p.pendVariant.uri = resolveURI(p.base, line)
		p.master.variants = append(p.master.variants, *p.pendVariant)
		p.pendVariant = nil
		p.isMaster = true
	case p.pendExtinf:
		// Checked before the append, so the slice never grows past the cap. A
		// playlist this large is well-formed HLS this source refuses, not a parse
		// failure, so it is ErrUnsupportedPlaylist rather than ErrMalformedPlaylist.
		if len(p.media.segments) >= MaxSegmentsPerPlaylist {
			return fmt.Errorf("%w: playlist declares more than %d segments",
				ErrUnsupportedPlaylist, MaxSegmentsPerPlaylist)
		}
		p.media.segments = append(p.media.segments, mediaSegment{
			seq:           p.media.mediaSequence + uint64(len(p.media.segments)),
			uri:           resolveURI(p.base, line),
			duration:      p.pendDur,
			discontinuity: p.pendDisc,
			gap:           p.pendGap,
			initURI:       p.curInitURI,
		})
		p.pendExtinf, p.pendDisc, p.pendGap = false, false, false
	default:
		return fmt.Errorf("%w: URI %q with no preceding EXTINF or STREAM-INF", ErrMalformedPlaylist, line)
	}
	return nil
}

// handleTag applies one #EXT tag to the parser state. Unknown tags are ignored.
func (p *playlistParser) handleTag(tag, attr string) error {
	switch tag {
	case "#EXT-X-VERSION":
		p.media.version, _ = strconv.Atoi(strings.TrimSpace(attr))
	case "#EXT-X-TARGETDURATION":
		p.isMedia = true
		secs, err := strconv.Atoi(strings.TrimSpace(attr))
		if err != nil || secs <= 0 || secs > maxPlaylistSeconds {
			return fmt.Errorf("%w: bad EXT-X-TARGETDURATION %q", ErrMalformedPlaylist, attr)
		}
		p.media.targetDuration = time.Duration(secs) * time.Second
		p.haveTgt = true
	case "#EXT-X-MEDIA-SEQUENCE":
		seq, err := strconv.ParseUint(strings.TrimSpace(attr), 10, 64)
		if err != nil {
			return fmt.Errorf("%w: bad EXT-X-MEDIA-SEQUENCE %q", ErrMalformedPlaylist, attr)
		}
		// ParseUint accepts any value up to MaxUint64, but each segment's absolute
		// number is mediaSequence plus its index in the playlist (handleURI), and
		// the index runs up to MaxSegmentsPerPlaylist-1 (the cap is checked before
		// each append, so len is at most MaxSegmentsPerPlaylist-1 at the point the
		// index is taken). A mediaSequence within that distance of MaxUint64 would
		// wrap a later segment's seq back through 0, breaking the seq-based reload
		// dedup and window arithmetic. Reject any value too large to add the largest
		// index without wrapping; the largest accepted value leaves the final
		// segment at exactly MaxUint64.
		if seq > math.MaxUint64-(MaxSegmentsPerPlaylist-1) {
			return fmt.Errorf("%w: EXT-X-MEDIA-SEQUENCE %q too large (would wrap segment numbering)", ErrMalformedPlaylist, attr)
		}
		p.media.mediaSequence = seq
	case "#EXT-X-DISCONTINUITY-SEQUENCE":
		dseq, err := strconv.ParseUint(strings.TrimSpace(attr), 10, 64)
		if err != nil {
			return fmt.Errorf("%w: bad EXT-X-DISCONTINUITY-SEQUENCE %q", ErrMalformedPlaylist, attr)
		}
		p.media.discontinuitySequence = dseq
	case "#EXT-X-ENDLIST":
		p.isMedia = true
		p.media.endList = true
	case "#EXTINF":
		p.isMedia = true
		dur, err := parseExtinf(attr)
		if err != nil {
			return err
		}
		p.pendExtinf, p.pendDur = true, dur
	case "#EXT-X-DISCONTINUITY":
		p.pendDisc = true
	case "#EXT-X-GAP":
		p.pendGap = true
	case "#EXT-X-KEY":
		// Encryption is out of scope; only an explicit METHOD=NONE is allowed.
		if m := attrValue(attr, "METHOD"); !strings.EqualFold(m, "NONE") {
			return fmt.Errorf("%w: encrypted content (EXT-X-KEY METHOD=%s)", ErrUnsupportedPlaylist, m)
		}
	case "#EXT-X-MAP":
		// An fMP4 (CMAF) initialization segment. It appears only in media
		// playlists and applies to every following segment. A BYTERANGE-scoped init
		// segment is out of scope (byte-range fetching is not implemented); a map
		// with no URI is malformed.
		p.isMedia = true
		pairs := splitAttrs(attr)
		if lookupAttr(pairs, "BYTERANGE") != "" {
			return fmt.Errorf("%w: EXT-X-MAP BYTERANGE is not supported", ErrUnsupportedPlaylist)
		}
		uri := lookupAttr(pairs, "URI")
		if uri == "" {
			return fmt.Errorf("%w: EXT-X-MAP has no URI", ErrMalformedPlaylist)
		}
		p.curInitURI = resolveURI(p.base, uri)
	case "#EXT-X-BYTERANGE":
		return fmt.Errorf("%w: EXT-X-BYTERANGE segments are not supported", ErrUnsupportedPlaylist)
	case "#EXT-X-STREAM-INF":
		p.isMaster = true
		pairs := splitAttrs(attr)
		bw, _ := strconv.Atoi(lookupAttr(pairs, "BANDWIDTH"))
		p.pendVariant = &variant{bandwidth: bw, audioGroup: lookupAttr(pairs, "AUDIO")}
	case "#EXT-X-MEDIA":
		p.isMaster = true
		pairs := splitAttrs(attr)
		if strings.EqualFold(lookupAttr(pairs, "TYPE"), "AUDIO") {
			uri := lookupAttr(pairs, "URI")
			if uri != "" {
				uri = resolveURI(p.base, uri)
			}
			p.master.audio = append(p.master.audio, rendition{
				uri:       uri,
				groupID:   lookupAttr(pairs, "GROUP-ID"),
				isDefault: strings.EqualFold(lookupAttr(pairs, "DEFAULT"), "YES"),
			})
		}
	default:
		// Unknown or unhandled tags (EXT-X-PROGRAM-DATE-TIME,
		// EXT-X-INDEPENDENT-SEGMENTS, plain comments) are ignored per RFC 8216.
	}
	return nil
}

// result decides whether the parsed lines form a media or a master playlist, or
// neither, applying the media-playlist target-duration requirement.
func (p *playlistParser) result() (*mediaPlaylist, *masterPlaylist, error) {
	if p.isMaster && p.isMedia {
		return nil, nil, fmt.Errorf("%w: body mixes master and media playlist tags", ErrMalformedPlaylist)
	}
	if p.isMaster {
		return nil, &p.master, nil
	}
	if p.isMedia {
		if !p.haveTgt {
			return nil, nil, fmt.Errorf("%w: media playlist has no EXT-X-TARGETDURATION", ErrMalformedPlaylist)
		}
		return &p.media, nil, nil
	}
	return nil, nil, fmt.Errorf("%w: body is neither a media nor a master playlist", ErrMalformedPlaylist)
}

// selectMediaURL picks the media-playlist URL to open from a master playlist. It
// chooses the lowest-bandwidth variant, then resolves its audio: when that
// variant references an AUDIO group whose renditions carry their own URI, the
// group's default (or first) rendition URI is used, since the variant itself may
// be video-only; otherwise the variant URL is used (the audio is muxed in). A
// master with no variant and no audio rendition URL has nothing to play.
func (m *masterPlaylist) selectMediaURL() (string, error) {
	if len(m.variants) == 0 {
		if r, ok := pickAudio(m.audio, ""); ok && r.uri != "" {
			return r.uri, nil
		}
		return "", fmt.Errorf("%w: master playlist has no audio-bearing variant", ErrUnsupportedPlaylist)
	}
	lowest := m.variants[0]
	for _, v := range m.variants[1:] {
		if v.bandwidth < lowest.bandwidth {
			lowest = v
		}
	}
	if lowest.audioGroup != "" {
		if r, ok := pickAudio(m.audio, lowest.audioGroup); ok && r.uri != "" {
			return r.uri, nil
		}
	}
	if lowest.uri == "" {
		return "", fmt.Errorf("%w: selected variant has no URI", ErrUnsupportedPlaylist)
	}
	return lowest.uri, nil
}

// pickAudio returns the default (or first) audio rendition in group, or, when
// group is empty, across all groups. ok is false when there is no candidate.
func pickAudio(renditions []rendition, group string) (rendition, bool) {
	var first *rendition
	for i := range renditions {
		r := &renditions[i]
		if group != "" && r.groupID != group {
			continue
		}
		if r.isDefault {
			return *r, true
		}
		if first == nil {
			first = r
		}
	}
	if first != nil {
		return *first, true
	}
	return rendition{}, false
}

// maxPlaylistSeconds bounds a parsed EXTINF or target duration. A real segment
// or target duration is seconds to tens of seconds; a value past a day is a
// malformed or hostile playlist, and rejecting it keeps the remote number from
// overflowing the int64 nanosecond range when scaled to a time.Duration.
const maxPlaylistSeconds = 24 * 60 * 60

// parseExtinf parses an EXTINF attribute ("9.9,title" or "10") into a duration.
func parseExtinf(attr string) (time.Duration, error) {
	field, _, _ := strings.Cut(attr, ",")
	secs, err := strconv.ParseFloat(strings.TrimSpace(field), 64)
	// ParseFloat accepts "NaN" and the infinities; NaN passes both range checks,
	// so reject any non-finite value before scaling it to a time.Duration.
	if err != nil || math.IsNaN(secs) || secs < 0 || secs > maxPlaylistSeconds {
		return 0, fmt.Errorf("%w: bad EXTINF duration %q", ErrMalformedPlaylist, field)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// splitLines splits an m3u8 body into lines, tolerating both LF and CRLF and a
// leading UTF-8 BOM. It splits the body string directly: strings.Split returns
// substrings that alias the one body string rather than copying per line, so this
// is two allocations regardless of line count. A byte-scan that stringifies each
// line individually was measured slower and higher-allocation on every playlist
// size (the substring aliasing is the cheaper design), so it is deliberately not
// used here.
func splitLines(s string) []string {
	s = strings.TrimPrefix(s, "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Split(s, "\n")
}

// resolveURI resolves a possibly-relative playlist/segment URI against base,
// returning an absolute URL string. It uses url.ResolveReference, which handles
// relative paths, "../" traversal, and absolute URIs safely. An unparseable URI
// is returned unchanged, to be surfaced later by the fetch.
func resolveURI(base *url.URL, ref string) string {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return ref
	}
	if base == nil {
		return u.String()
	}
	return base.ResolveReference(u).String()
}

// attrValue returns the value of key in an attribute list, unquoting a quoted
// value. Keys are matched case-insensitively; a missing key yields "".
func attrValue(attrs, key string) string {
	return lookupAttr(splitAttrs(attrs), key)
}

// lookupAttr returns the value of key in a pre-split attribute list (from
// splitAttrs), matched case-insensitively with surrounding whitespace and the
// enclosing quotes stripped, or "" if absent. A caller reading more than one key
// from the same tag splits once with splitAttrs and queries the result
// repeatedly, rather than re-splitting the whole list on every lookup the way
// attrValue does; #EXT-X-MEDIA alone read four keys per line.
func lookupAttr(pairs []string, key string) string {
	for _, kv := range pairs {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), key) {
			return strings.Trim(strings.TrimSpace(v), "\"")
		}
	}
	return ""
}

// splitAttrs splits a comma-separated attribute list, honoring double quotes so a
// comma inside a quoted value (a CODECS list, a NAME) does not split the entry.
func splitAttrs(attrs string) []string {
	var out []string
	var b strings.Builder
	inQuote := false
	for _, r := range attrs {
		switch {
		case r == '"':
			inQuote = !inQuote
			b.WriteRune(r)
		case r == ',' && !inQuote:
			out = append(out, b.String())
			b.Reset()
		default:
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
