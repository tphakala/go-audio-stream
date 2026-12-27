package doctor

import (
	"encoding/binary"
	"errors"
	"io"
	"time"

	aacpcm "github.com/tphakala/go-aac/pcm"
	"github.com/tphakala/go-opus/opus"
	wav "github.com/tphakala/go-wav"
	wavpcm "github.com/tphakala/go-wav/pcm"

	audiostream "github.com/tphakala/go-audio-stream"
	"github.com/tphakala/go-audio-stream/rtsp"
)

// unsupportedListenReason is the ListenResult.SkipReason for a track whose
// codec the listen check does not handle: CodecUnknown, and any non-audio
// track, since only CodecAAC, CodecMP4ALATM, CodecOpus, CodecG711, CodecG726,
// and CodecL16 have a decode or pass-through path to PCM.
const unsupportedListenReason = "codec not supported for the listen check"

// noAudioCaptured is the report's result phrase for a capture without a single
// frame, and the ListenResult.SkipReason when there is no audio to write.
const noAudioCaptured = "no audio captured"

// latmInBandUnlearnedReason and latmOutOfBandMissingReason are the two
// ListenResult.SkipReason strings for an MP4A-LATM track that reached the listen
// check with no AudioSpecificConfig, naming which family left it empty. They are
// exported to the package (rather than inline literals) so a test can assert the
// exact reason against the same constant the production path emits, turning a
// reword into a build break rather than a silent string-compare drift.
const (
	latmInBandUnlearnedReason  = "latm: no AudioSpecificConfig (in-band config not yet learned)"
	latmOutOfBandMissingReason = "latm: no AudioSpecificConfig (out-of-band StreamMuxConfig missing or did not parse)"
)

// opusMaxFrameSamples bounds a decode buffer for one Opus frame: 120 ms at
// 48 kHz, the longest frame duration RFC 6716 defines.
const opusMaxFrameSamples = 5760

// writeWAV decodes or passes through the captured frames for track and
// writes a WAV to w. It dispatches on the track codec: AAC (and MP4A-LATM,
// which delivers AAC access units) via go-aac, Opus via go-opus, G.711, G.726
// and L16 pass-through, all written with go-wav.
// It returns a ListenResult describing what was written, or Skipped with a
// reason when there is nothing to write (no captured audio) or when the
// track's codec or stream cannot be turned into PCM at all (an unsupported
// codec, input a decoder refuses to construct against, such as a quirky
// AudioSpecificConfig, or a capture in which nothing decodes). A reason that lies
// in the codec is given before the empty capture, because it can be the cause of
// it. A quirk of the captured stream must never crash the tool. A non-nil error
// means the WAV output itself could not be produced, for example a write failure
// on w. senderStart is the sender's time of frames[0], or zero when it is unknown.
func writeWAV(w io.Writer, track rtsp.Track, frames []CapturedFrame, senderStart time.Time) (ListenResult, error) {
	var write func(io.Writer, rtsp.Track, []CapturedFrame, time.Time) (ListenResult, error)
	switch codec := track.Codec.(type) {
	case audiostream.CodecG711, audiostream.CodecG726, audiostream.CodecL16:
		write = writeWAVPCM
	case audiostream.CodecOpus:
		write = writeWAVOpus
	case audiostream.CodecAAC:
		write = writeWAVAAC
	case audiostream.CodecMP4ALATM:
		if len(codec.AudioSpecificConfig) == 0 {
			// Tested before the frames: until its config arrives the client rejects
			// every packet of the track, so this is why such a capture is empty.
			return ListenResult{Skipped: true, SkipReason: latmNoConfigReason(codec)}, nil
		}
		write = writeWAVLATM
	default:
		return ListenResult{Skipped: true, SkipReason: unsupportedListenReason}, nil
	}
	if len(frames) == 0 {
		return ListenResult{Skipped: true, SkipReason: noAudioCaptured}, nil
	}
	return write(w, track, frames, senderStart)
}

// writeWAVPCM concatenates the already-linear s16le PCM the library
// delivers for G.711 (Frame.Data is decompanded on arrival) and for L16
// (Frame.Data is byte-swapped to little-endian on arrival), and writes it
// once with go-wav. Both codecs hand the doctor PCM in the same shape, so
// they share this one codec-agnostic pass-through path.
func writeWAVPCM(w io.Writer, track rtsp.Track, frames []CapturedFrame, senderStart time.Time) (ListenResult, error) {
	channels := max(track.Channels, 1)

	total := 0
	for i := range frames {
		total += len(frames[i].Data)
	}
	if total == 0 {
		// An empty G.711 or G.726 payload is delivered as a frame without data.
		return ListenResult{Skipped: true, SkipReason: noAudioCaptured}, nil
	}
	pcm := make([]byte, 0, total)
	for i := range frames {
		if len(pcm) == 0 && len(frames[i].Data) > 0 {
			senderStart = startAt(senderStart, frames, i)
		}
		pcm = append(pcm, frames[i].Data...)
	}

	cfg := wavpcm.Config{SampleRate: track.ClockRate, BitDepth: 16, Channels: channels, Format: wav.SampleFormatPCM, Bext: buildBext(senderStart, track.ClockRate)}
	if err := wavpcm.EncodeInterleaved(w, cfg, pcm); err != nil {
		return ListenResult{}, err
	}

	return ListenResult{
		Written:     true,
		SampleRate:  track.ClockRate,
		Channels:    channels,
		Frames:      len(pcm) / 2 / channels,
		SenderStart: senderStart,
	}, nil
}

// writeWAVOpus decodes each RTP Opus packet (RFC 7587: always 48 kHz) and
// streams the PCM to go-wav. A packet the decoder rejects is a stream
// quirk: it is skipped rather than aborting the whole capture.
// A track advertising a channel count the codec cannot decode (outside 1
// or 2) is Skipped at construction, the same treatment as a quirky AAC
// AudioSpecificConfig; a capture in which every packet fails to decode is
// likewise Skipped, never reported as a successfully written (empty) WAV.
func writeWAVOpus(w io.Writer, track rtsp.Track, frames []CapturedFrame, senderStart time.Time) (ListenResult, error) {
	const opusSampleRate = 48000
	ch := max(track.Channels, 1)

	dec, err := opus.NewDecoder(opusSampleRate, ch)
	if err != nil {
		// A channel count the codec cannot decode is a stream quirk (the
		// same treatment as a quirky AAC AudioSpecificConfig), reported as
		// Skipped rather than failing the run.
		return ListenResult{Skipped: true, SkipReason: "opus: " + err.Error()}, nil //nolint:nilerr // intentional: see comment above.
	}

	var enc *wavpcm.Encoder // opened at the first packet that decodes
	buf := make([]int16, opusMaxFrameSamples*ch)
	var totalSamples int
	for i := range frames {
		n, decErr := dec.Decode(frames[i].Data, buf)
		if decErr != nil {
			// A malformed packet is a stream quirk, not a fatal error: skip
			// it and keep decoding the rest of the capture.
			continue
		}
		if enc == nil {
			senderStart = startAt(senderStart, frames, i)
			enc, err = wavpcm.NewEncoder(w, wavpcm.Config{SampleRate: opusSampleRate, BitDepth: 16, Channels: ch, Format: wav.SampleFormatPCM, Bext: buildBext(senderStart, opusSampleRate)})
			if err != nil {
				return ListenResult{}, err
			}
		}
		if _, werr := enc.Write(int16sToLE(buf[:n*ch])); werr != nil {
			return ListenResult{}, werr
		}
		totalSamples += n
	}
	if enc == nil {
		// Every captured packet failed to decode: the stream is not usable
		// Opus, a quirk worth surfacing rather than a clean, silent WAV.
		return ListenResult{Skipped: true, SkipReason: "opus: no packets decoded"}, nil
	}
	if err := enc.Close(); err != nil {
		return ListenResult{}, err
	}

	return ListenResult{
		Written:     true,
		SampleRate:  opusSampleRate,
		Channels:    ch,
		Frames:      totalSamples,
		SenderStart: senderStart,
	}, nil
}

// writeWAVAAC decodes a CodecAAC track's captured access units to WAV.
func writeWAVAAC(w io.Writer, track rtsp.Track, frames []CapturedFrame, senderStart time.Time) (ListenResult, error) {
	codec, ok := track.Codec.(audiostream.CodecAAC)
	if !ok {
		return ListenResult{Skipped: true, SkipReason: unsupportedListenReason}, nil
	}
	return decodeAACAccessUnits(w, frames, senderStart, codec.AudioSpecificConfig, "aac")
}

// latmNoConfigReason names why a CodecMP4ALATM track reached the listen check with
// no AudioSpecificConfig. In-band (cpresent=1, or absent, which defaults to
// in-band) learns a config the SDP does not carry from a packet via
// OnCodecUpdate; the doctor captures that (see rtspProber.onCodecUpdate) and
// overlays it, so the ASC is empty only when the SDP has no usable config= and
// no packet resolved one within the capture window.
// Out-of-band (cpresent=0) resolves its ASC from the SDP StreamMuxConfig at
// Describe (rtsp.resolveLATMASC); a config that is missing or fails to parse
// leaves the ASC nil.
func latmNoConfigReason(codec audiostream.CodecMP4ALATM) string {
	if codec.MuxConfigPresent {
		return latmInBandUnlearnedReason
	}
	return latmOutOfBandMissingReason
}

// writeWAVLATM decodes a CodecMP4ALATM track's captured access units to WAV.
// MP4A-LATM (RFC 3016) delivers AAC access units, so the doctor decodes them
// exactly like AAC using the ASC the depacketizer extracted from the
// StreamMuxConfig. writeWAV has already Skipped a track without one.
func writeWAVLATM(w io.Writer, track rtsp.Track, frames []CapturedFrame, senderStart time.Time) (ListenResult, error) {
	codec, ok := track.Codec.(audiostream.CodecMP4ALATM)
	if !ok {
		return ListenResult{Skipped: true, SkipReason: unsupportedListenReason}, nil
	}
	return decodeAACAccessUnits(w, frames, senderStart, codec.AudioSpecificConfig, "latm")
}

// decodeAACAccessUnits decodes the captured access units against asc, the
// AudioSpecificConfig, and streams the PCM to go-wav. reasonPrefix ("aac" or
// "latm") labels the codec in a Skipped result's reason. As in writeWAVOpus, a
// unit the decoder rejects is skipped, and a capture in which no unit decodes is
// Skipped. That reason carries the decoder's own, the only hint that a stream is
// HE-AAC its ASC does not signal rather than a damaged one. An ASC the decoder
// refuses (ErrUnsupported or ErrCorruptStream, which includes an absent ASC) is a
// quirk of the source stream too, not a tool failure. Shared by the CodecAAC and
// CodecMP4ALATM paths, which differ only in where the ASC comes from.
func decodeAACAccessUnits(w io.Writer, frames []CapturedFrame, senderStart time.Time, asc []byte, reasonPrefix string) (ListenResult, error) {
	dec, err := aacpcm.NewRawDecoder(asc)
	if err != nil {
		if errors.Is(err, aacpcm.ErrUnsupported) || errors.Is(err, aacpcm.ErrCorruptStream) {
			return ListenResult{Skipped: true, SkipReason: reasonPrefix + ": " + err.Error()}, nil
		}
		return ListenResult{}, err
	}
	rate, channels := dec.SampleRate(), dec.Channels()

	var enc *wavpcm.Encoder // opened at the first unit that decodes
	var pcm []byte
	var totalSamples int
	var rejected string // the decoder's reason for the last unit it refused
	for i := range frames {
		out, n, decErr := dec.DecodeFrame(pcm[:0], frames[i].Data)
		if decErr != nil {
			rejected = decErr.Error()
			continue
		}
		if enc == nil {
			senderStart = startAt(senderStart, frames, i)
			enc, err = wavpcm.NewEncoder(w, wavpcm.Config{SampleRate: rate, BitDepth: 16, Channels: channels, Format: wav.SampleFormatPCM, Bext: buildBext(senderStart, rate)})
			if err != nil {
				return ListenResult{}, err
			}
		}
		if _, werr := enc.Write(out); werr != nil {
			return ListenResult{}, werr
		}
		pcm = out
		totalSamples += n
	}
	if enc == nil {
		return ListenResult{Skipped: true, SkipReason: reasonPrefix + ": no access units decoded: " + rejected}, nil
	}
	if err := enc.Close(); err != nil {
		return ListenResult{}, err
	}

	return ListenResult{
		Written:     true,
		SampleRate:  rate,
		Channels:    channels,
		Frames:      totalSamples,
		SenderStart: senderStart,
	}, nil
}

// startAt returns the sender's time of frames[i], which supplies the WAV's first
// sample, from start, that of frames[0]. A zero start stays zero.
func startAt(start time.Time, frames []CapturedFrame, i int) time.Time {
	if start.IsZero() {
		return start
	}
	return start.Add(frames[i].PTS - frames[0].PTS)
}

// int16sToLE encodes interleaved little-endian s16 PCM from s.
func int16sToLE(s []int16) []byte {
	b := make([]byte, len(s)*2)
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(v)) //nolint:gosec // int16 to uint16 is a same-width reinterpretation, not a truncation.
	}
	return b
}
