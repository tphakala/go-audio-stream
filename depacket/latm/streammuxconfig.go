package latm

import "fmt"

// bitReader reads bits MSB-first from a byte slice, tracking a bit
// position. It is modeled on the depacket/aac AU-header bit reader: a read
// loads the whole bytes a field spans into a uint64 accumulator instead of
// indexing one bit at a time, then shifts and masks the field out.
type bitReader struct {
	buf []byte
	pos int // next bit to read, counted from the start of buf
}

// read reads the next n bits (0 <= n <= 32) MSB-first and returns them as
// the low n bits of v. ok is false when fewer than n bits remain, in which
// case the reader's position is left unchanged and the caller should treat
// the input as truncated.
func (r *bitReader) read(n int) (v uint64, ok bool) {
	if n == 0 {
		return 0, true
	}
	if r.pos+n > len(r.buf)*8 {
		return 0, false
	}
	firstByte := r.pos / 8
	lastByte := (r.pos + n - 1) / 8
	var acc uint64
	// Range over the exact byte span so the compiler elides the per-iteration
	// bounds check; lastByte < len(r.buf) by the guard above. An index loop, or
	// a pre-loop `_ = r.buf[lastByte]` hint, does not eliminate it.
	for _, x := range r.buf[firstByte : lastByte+1] {
		acc = acc<<8 | uint64(x)
	}
	rightPad := (lastByte+1)*8 - (r.pos + n)
	v = (acc >> uint(rightPad)) & ((uint64(1) << uint(n)) - 1)
	r.pos += n
	return v, true
}

// byteAlign advances r's bit position to the next byte boundary, discarding
// any unread bits of the current byte. It is a no-op when r is already
// byte-aligned. Used at the end of an in-band AudioMuxElement, where the
// bitstream is not byte-aligned to begin with.
func (r *bitReader) byteAlign() {
	if rem := r.pos % 8; rem != 0 {
		r.pos += 8 - rem
	}
}

// skip moves past the next n bits if they are v, and reports whether they were.
func (r *bitReader) skip(n int, v uint64) bool {
	start := r.pos
	if got, ok := r.read(n); ok && got == v {
		return true
	}
	r.pos = start
	return false
}

// restZero reports whether every unread bit is zero, also when there is none.
func (r *bitReader) restZero() bool {
	if r.pos >= len(r.buf)*8 {
		return true
	}
	return r.buf[r.pos/8]<<(r.pos%8) == 0 && allZero(r.buf[r.pos/8+1:])
}

// blitBits copies n bits from buf starting at bit offset start (MSB-first)
// into dst[0:len(dst)], left-justified, zero-padding the trailing bits of the
// final byte. len(dst) must equal (n+7)/8. It works one destination byte at a
// time: each output byte is the source window [start+8j, start+8j+8) shifted
// into place (a plain copy when the source is byte-aligned), rather than
// testing one source bit at a time, so it touches roughly 8x fewer bytes on a
// large in-band AU. The caller guarantees start+n <= len(buf)*8.
func blitBits(dst, buf []byte, start, n int) {
	if n == 0 {
		return
	}
	sb := start / 8
	shift := start % 8
	size := len(dst)
	if shift == 0 {
		copy(dst, buf[sb:sb+size])
	} else {
		for j := range size {
			hi := buf[sb+j] << shift
			var lo byte
			if sb+j+1 < len(buf) {
				lo = buf[sb+j+1] >> (8 - shift)
			}
			dst[j] = hi | lo
		}
	}
	// Zero-pad the bits after the field within the final byte. Direct
	// assignment above already set every byte, so no separate clear is needed.
	if rem := n & 7; rem != 0 {
		dst[size-1] &= ^byte(0xFF >> rem)
	}
}

// extractBitsInto copies n bits from buf starting at bit offset start (MSB
// first) into a byte-aligned slice via blitBits, left-justifying the bits and
// zero-padding any trailing bits of the final byte. It reuses dst's backing
// array when that already has enough capacity; pass nil to always allocate a
// fresh slice. The caller guarantees start+n <= len(buf)*8.
func extractBitsInto(dst, buf []byte, start, n int) []byte {
	size := (n + 7) / 8
	if cap(dst) < size {
		dst = make([]byte, size)
	} else {
		dst = dst[:size]
	}
	blitBits(dst, buf, start, n)
	return dst
}

// appendBits grows dst by n bits worth of bytes (via append) and writes n bits
// from buf starting at bit offset start (MSB first) into that freshly appended
// region via blitBits, left-justified. dst's prior content is left untouched.
// The caller guarantees start+n <= len(buf)*8.
func appendBits(dst, buf []byte, start, n int) []byte {
	size := (n + 7) / 8
	base := len(dst)
	dst = append(dst, make([]byte, size)...)
	blitBits(dst[base:base+size], buf, start, n)
	return dst
}

// streamMuxConfig holds the mux parameters this package retains from a
// parsed StreamMuxConfig. audioMuxVersion, allStreamsSameTimeFraming,
// numProgram, numLayer, and frameLengthType are validated during parse and not
// retained, since this package requires them fixed at 0, 1, 0, 0, and 0
// respectively.
type streamMuxConfig struct {
	numSubFrames  int
	otherDataBits int // bits behind the payloads of each AudioMuxElement
}

// parseStreamMuxConfig parses an out-of-band StreamMuxConfig (the SDP
// config= bytes): a byte-aligned bitstream starting at audioMuxVersion. Unlike
// an in-band one it may end after the AudioSpecificConfig. It wraps
// parseStreamMuxConfigBits with a fresh bitReader positioned at bit 0, after
// capping buf at MaxStreamMuxConfigBytes so a malformed escape-coded
// field cannot walk an unbounded input.
func parseStreamMuxConfig(buf []byte) (smc streamMuxConfig, asc []byte, err error) {
	if len(buf) > MaxStreamMuxConfigBytes {
		buf = buf[:MaxStreamMuxConfigBytes]
	}
	// The out-of-band ASC is parsed once at New and must stay stable, so it
	// takes a freshly allocated buffer (nil scratch) rather than a reused one.
	return parseStreamMuxConfigBits(&bitReader{buf: buf}, nil, true)
}

// parseStreamMuxConfigBits parses a StreamMuxConfig from r's current bit
// position, which need not be byte-aligned: the in-band case starts right
// after the leading useSameStreamMux bit, reading directly from the RTP
// payload buffer. It supports exactly the shape this package targets:
// audioMuxVersion 0, allStreamsSameTimeFraming 1, one program, one layer,
// frameLengthType 0, and an AudioSpecificConfig that skipASC reads; any other shape
// returns ErrUnsupportedMux or ErrUnsupportedASC. It returns ErrTruncated
// when r's buffer ends before a declared field is complete.
//
// ascDst is an optional scratch buffer the extracted ASC is packed into,
// reused when it already has enough capacity; pass nil to always allocate.
//
// outOfBand allows a config that ends after the ASC, and an SBR sync extension in
// it. In-band the payload follows, so neither could be told from it.
func parseStreamMuxConfigBits(r *bitReader, ascDst []byte, outOfBand bool) (smc streamMuxConfig, asc []byte, err error) {
	audioMuxVersion, ok := r.read(1)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	if audioMuxVersion != 0 {
		return streamMuxConfig{}, nil, fmt.Errorf("%w: audioMuxVersion %d", ErrUnsupportedMux, audioMuxVersion)
	}

	allStreamsSameTimeFraming, ok := r.read(1)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	if allStreamsSameTimeFraming != 1 {
		return streamMuxConfig{}, nil, fmt.Errorf("%w: allStreamsSameTimeFraming %d", ErrUnsupportedMux, allStreamsSameTimeFraming)
	}

	numSubFrames, ok := r.read(6)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	// numSubFrames is a 6-bit field, so numSubFrames+1 tops out at 64,
	// exactly MaxSubFrames: this guard is currently a structural no-op. It
	// stays as defensive coding against the named constant, so a future
	// widening of the field (or a lowered MaxSubFrames) stays enforced.
	if numSubFrames+1 > MaxSubFrames {
		return streamMuxConfig{}, nil, fmt.Errorf("%w: numSubFrames %d exceeds cap", ErrUnsupportedMux, numSubFrames)
	}

	numProgram, ok := r.read(4)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	if numProgram != 0 {
		return streamMuxConfig{}, nil, fmt.Errorf("%w: numProgram %d", ErrUnsupportedMux, numProgram)
	}

	numLayer, ok := r.read(3)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	if numLayer != 0 {
		return streamMuxConfig{}, nil, fmt.Errorf("%w: numLayer %d", ErrUnsupportedMux, numLayer)
	}

	ascStart, ended := r.pos, false
	if err := skipASC(r); err != nil {
		return streamMuxConfig{}, nil, err
	}
	if outOfBand {
		// GStreamer's rtpmp4apay ends the config after the ASC and only pads the last
		// byte, which means the same as the missing fields all being zero. Its ASC may
		// also carry the SBR sync extension. A complete config cannot be mistaken for
		// one: it would need frameLengthType 2.
		if err := skipSyncExtension(r); err != nil {
			return streamMuxConfig{}, nil, err
		}
		ended = r.restZero()
	}
	asc = extractBitsInto(ascDst, r.buf, ascStart, r.pos-ascStart)
	if ended {
		return streamMuxConfig{numSubFrames: int(numSubFrames)}, asc, nil
	}

	frameLengthType, ok := r.read(3)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	if frameLengthType != 0 {
		return streamMuxConfig{}, nil, fmt.Errorf("%w: frameLengthType %d", ErrUnsupportedMux, frameLengthType)
	}

	if _, ok := r.read(8); !ok { // latmBufferFullness, not retained.
		return streamMuxConfig{}, nil, ErrTruncated
	}

	otherDataPresent, ok := r.read(1)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	otherDataBits := 0
	for more := otherDataPresent; more == 1; {
		v, ok := r.read(9) // otherDataLenEsc, otherDataLenTmp
		if !ok {
			return streamMuxConfig{}, nil, ErrTruncated
		}
		more = v >> 8
		otherDataBits = otherDataBits<<8 | int(v&0xFF)
		if otherDataBits > MaxMuxSlotBytes*8 { // no element holds that much
			return streamMuxConfig{}, nil, fmt.Errorf("%w: %d bits of other data exceed cap", ErrUnsupportedMux, otherDataBits)
		}
	}

	crcCheckPresent, ok := r.read(1)
	if !ok {
		return streamMuxConfig{}, nil, ErrTruncated
	}
	if crcCheckPresent == 1 {
		if _, ok := r.read(8); !ok { // crcCheckSum, not retained.
			return streamMuxConfig{}, nil, ErrTruncated
		}
	}

	return streamMuxConfig{numSubFrames: int(numSubFrames), otherDataBits: otherDataBits}, asc, nil
}

// skipASC moves past an AudioSpecificConfig that starts at r's current bit
// position, for the GA object types this package supports (1, 2, 3, 4, 6,
// 7). HE-AAC may announce itself ahead of them with type 5, or 29 with PS; the
// rate of the extension and the type of the core codec then follow the channels
// (ISO/IEC 14496-3, AudioSpecificConfig).
// This minimal parse reads only the plain GA fields that AAC-LC and its GA
// siblings carry, whose extensionFlag is 0, and the layerNr of type 6; an ASC that
// sets extensionFlag (additional GASpecificConfig bits this parse does not consume)
// is rejected with ErrUnsupportedASC rather than mis-parsed, matching the
// audioObjectType rejection. What the config says about the frame length is read by
// internal/asc.
func skipASC(r *bitReader) error {
	aot, err := readObjectType(r)
	if err != nil {
		return err
	}
	if err := skipSamplingFrequency(r); err != nil {
		return err
	}
	channelConfiguration, ok := r.read(4)
	if !ok {
		return ErrTruncated
	}
	if aot == aotSBR || aot == aotPS {
		if err := skipSamplingFrequency(r); err != nil { // of the extension
			return err
		}
		if aot, err = readObjectType(r); err != nil {
			return err
		}
	}
	switch aot {
	case 1, 2, 3, 4, 6, 7:
		// GA object types this parse supports.
	default:
		return fmt.Errorf("%w: audioObjectType %d", ErrUnsupportedASC, aot)
	}
	if channelConfiguration == 0 {
		// ISO 14496-3: channelConfiguration == 0 means the channel layout is
		// carried in a program_config_element() that GASpecificConfig parses
		// immediately after extensionFlag. This minimal parse does not decode
		// the PCE, so reading on would interpret its bits as frameLengthType
		// and the following mux fields. Reject it, matching the object type and
		// extensionFlag rejections.
		return fmt.Errorf("%w: channelConfiguration 0 (program_config_element)", ErrUnsupportedASC)
	}

	if _, ok := r.read(1); !ok { // frameLengthFlag.
		return ErrTruncated
	}

	dependsOnCoreCoder, ok := r.read(1)
	if !ok {
		return ErrTruncated
	}
	if dependsOnCoreCoder == 1 {
		if _, ok := r.read(14); !ok { // coreCoderDelay.
			return ErrTruncated
		}
	}

	extensionFlag, ok := r.read(1)
	if !ok {
		return ErrTruncated
	}
	if aot == aotScalable {
		if _, ok := r.read(3); !ok { // layerNr.
			return ErrTruncated
		}
	}
	if extensionFlag == 1 {
		// ISO 14496-3: extensionFlag == 1 means additional GASpecificConfig
		// bits follow (for the AAC-scalable / ER object types, or the AOT-22
		// extension) that this minimal parse does not consume. Reading on would
		// leave the extracted ASC short and misalign the following
		// frameLengthType read, so reject it outright, as above.
		return fmt.Errorf("%w: extensionFlag set", ErrUnsupportedASC)
	}

	return nil
}

// The sync extension that signals SBR and PS behind an ASC a decoder without them
// can read (ISO/IEC 14496-3, AudioSpecificConfig).
const (
	syncExtensionSBR = 0x2b7 // 11 bits
	syncExtensionPS  = 0x548 // 11 bits
	aotSBR           = 5
	aotScalable      = 6 // AAC Scalable
	aotPS            = 29
)

// readObjectType reads an audioObjectType with its escape code.
func readObjectType(r *bitReader) (uint64, error) {
	aot, ok := r.read(5)
	if ok && aot == 31 {
		aot, ok = r.read(6)
		aot += 32
	}
	if !ok {
		return 0, ErrTruncated
	}
	return aot, nil
}

// skipSamplingFrequency moves past a samplingFrequencyIndex and the explicit rate that
// follows its escape code.
func skipSamplingFrequency(r *bitReader) error {
	sfi, ok := r.read(4)
	if ok && sfi == 15 {
		_, ok = r.read(24)
	}
	if !ok {
		return ErrTruncated
	}
	return nil
}

// skipSyncExtension moves past the sync extension after an ASC, if there is one. It
// returns ErrTruncated when r ends within it, and ErrUnsupportedASC when it is for
// anything but SBR.
func skipSyncExtension(r *bitReader) error {
	if !r.skip(11, syncExtensionSBR) {
		return nil
	}
	aot, ok := r.read(5)
	if !ok {
		return ErrTruncated
	}
	if aot != aotSBR {
		return fmt.Errorf("%w: extensionAudioObjectType %d", ErrUnsupportedASC, aot)
	}
	sbrPresentFlag, ok := r.read(1)
	if !ok {
		return ErrTruncated
	}
	if sbrPresentFlag == 0 {
		return nil
	}
	if err := skipSamplingFrequency(r); err != nil {
		return err
	}
	if r.skip(11, syncExtensionPS) {
		if _, ok := r.read(1); !ok { // psPresentFlag.
			return ErrTruncated
		}
	}
	return nil
}
