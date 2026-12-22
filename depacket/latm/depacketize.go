package latm

import "fmt"

// readMuxSlot reads one PayloadLengthInfo / PayloadMux pair starting at
// payload[offset]: MuxSlotLengthBytes as a byte sum (each 0xFF byte adds
// 255 and continues the sum; the terminating byte below 0xFF adds its own
// value and ends it), then that many payload bytes. It returns the AU bytes
// (aliasing payload) and the offset immediately after them.
func readMuxSlot(payload []byte, offset int) (data []byte, next int, err error) {
	length := 0
	for {
		if offset >= len(payload) {
			return nil, 0, ErrTruncated
		}
		b := payload[offset]
		offset++
		length += int(b)
		if length > MaxMuxSlotBytes {
			return nil, 0, ErrPayloadOverflow
		}
		if b != 0xFF {
			break
		}
	}
	if offset+length > len(payload) {
		return nil, 0, ErrPayloadOverflow
	}
	return payload[offset : offset+length], offset + length, nil
}

// checkSubFrames validates the retained numSubFrames against MaxSubFrames, for
// both the out-of-band and the in-band path. It is a structural no-op today
// (numSubFrames is a 6-bit field, so numSubFrames+1 tops out at exactly
// MaxSubFrames), kept as defensive coding against the named constant.
func (d *Depacketizer) checkSubFrames() error {
	if d.smc.numSubFrames+1 > MaxSubFrames {
		return fmt.Errorf("%w: numSubFrames %d exceeds cap", ErrUnsupportedMux, d.smc.numSubFrames)
	}
	return nil
}

// Depacketize processes one RTP payload and returns the access units it carries,
// in order. A payload holds one AudioMuxElement in the common case (one access
// unit for the single-subframe case, numSubFrames+1 for a multi-subframe one), but
// RFC 3016 permits more than one AudioMuxElement per payload, and every element is
// now consumed rather than the first alone with the rest silently dropped. The
// access units follow each other without a break, across elements too. A wholly
// zero trailing remainder is treated as byte-alignment or RTP padding and dropped.
// A malformed leading (first) element returns a sentinel error with no access
// units; a malformed trailing element delivers the complete leading elements and
// stops. More than MaxMuxElements elements delivers the leading MaxMuxElements and
// drops the rest (a bound against a crafted payload; legitimate traffic never
// packs that many). Any error is a sentinel and never a panic, and a non-nil error
// always means no access units were produced.
//
// A limitation of consuming several elements in one call: an inline config change
// mid-payload (a second in-band element with useSameStreamMux==0 carrying a
// different StreamMuxConfig) is honored for that element's access units, their
// length included, but a caller reading AudioSpecificConfig once after Depacketize
// returns sees only the last element's config. A config change mid-RTP-packet is
// pathological and this keeps the callback contract simple.
//
// marker and rtpTime are accepted for signature parity with the AAC depacketizer;
// LATM does not fragment across packets, so they are unused by the transform (the
// caller owns the clock).
//
// This package covers both out-of-band (Config.MuxConfigPresent == false,
// payload starts directly at PayloadLengthInfo, byte-aligned) and in-band
// (Config.MuxConfigPresent == true, payload starts at useSameStreamMux, not
// byte-aligned).
func (d *Depacketizer) Depacketize(payload []byte, marker bool, rtpTime uint32) ([]AU, error) {
	_ = marker  // LATM does not fragment across packets; unused by the transform.
	_ = rtpTime // the caller owns the clock.

	if d.cfg.MuxConfigPresent {
		return d.depacketizeInBand(payload)
	}
	// Defensive: New always sets haveSMC on out-of-band success, so this is
	// structurally unreachable here, like the numSubFrames cap guard in
	// checkSubFrames.
	if !d.haveSMC {
		return nil, ErrNoConfig
	}
	if err := d.checkSubFrames(); err != nil {
		return nil, err
	}

	// RFC 3016 permits more than one AudioMuxElement per RTP payload. The common
	// case is exactly one, exiting at the first `offset >= len(payload)` below
	// before the padding scan ever runs, so the single-element hot path is
	// unchanged.
	d.aus = d.aus[:0]
	offset := 0
	for elem := 0; ; elem++ {
		if elem >= MaxMuxElements {
			// The leading elements are valid audio; deliver them and stop rather
			// than dropping the whole packet or looping unbounded on a crafted one.
			// Return nil, not an error: the consumer treats a non-nil error as "no
			// usable access units", and the trailing-malformed path already returns
			// nil for the same deliver-leading reason, so the cap matches it.
			return d.aus, nil
		}
		auMark := len(d.aus)
		for range d.smc.numSubFrames + 1 {
			data, next, rerr := readMuxSlot(payload, offset)
			if rerr != nil {
				if elem == 0 {
					return nil, rerr
				}
				// A malformed trailing element: roll back its partial access units
				// and deliver the complete leading elements (better for a real-time
				// stream than dropping everything already parsed).
				d.aus = d.aus[:auMark]
				return d.aus, nil
			}
			offset = next
			d.aus = append(d.aus, AU{Data: data, Samples: d.samples, SampleRate: d.sampleRate})
		}

		if offset >= len(payload) {
			break // payload exhausted: the common single-element exit
		}
		if allZero(payload[offset:]) {
			break // trailing byte-alignment / RTP padding, not another element
		}
	}
	return d.aus, nil
}

// allZero reports whether every byte of b is zero. A wholly-zero remainder after
// a complete AudioMuxElement is treated as byte-alignment or RTP padding and
// dropped rather than parsed as another element. A trailing element consisting
// only of zero-length access units is therefore indistinguishable from padding
// and is likewise dropped, which is lossless since a zero-length access unit
// carries no audio.
func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

// depacketizeInBand handles Config.MuxConfigPresent == true: the whole
// AudioMuxElement, starting at useSameStreamMux, is driven through a
// bitReader rather than treated as byte-aligned. It reads useSameStreamMux;
// when 0 it parses and retains the inline StreamMuxConfig, when 1 it
// requires a previously retained one (ErrNoConfig otherwise). It then reads
// numSubFrames+1 PayloadLengthInfo/payload pairs as bit-level byte sums,
// repacking each subframe's payload bytes MSB-first into a distinct region
// of d.inBandData: the bytes are not aligned to the input's byte boundaries
// and cannot alias it directly, and every AU returned from one call must
// stay simultaneously valid, so each subframe is appended onto the shared
// buffer rather than overwriting the previous one.
func (d *Depacketizer) depacketizeInBand(payload []byte) ([]AU, error) {
	br := &bitReader{buf: payload}

	// One RTP payload may carry more than one AudioMuxElement (RFC 3016). The
	// common case is exactly one, breaking at the first `br.pos >= len` below
	// before the padding scan runs, so the single-element hot path is unchanged.
	// d.aus and d.inBandData are reset once and appended across every element.
	d.aus = d.aus[:0]
	d.inBandData = d.inBandData[:0]
	for elem := 0; ; elem++ {
		if elem >= MaxMuxElements {
			// Deliver the leading elements and stop; nil error for the same reason
			// as the out-of-band cap and the trailing-malformed path (the consumer
			// treats err != nil as no usable access units).
			return d.aus, nil
		}
		auMark := len(d.aus)
		if err := d.depacketizeInBandElement(br); err != nil {
			if elem == 0 {
				return nil, err
			}
			// A malformed trailing element: roll back its partial access units
			// (d.inBandData scratch need not shrink; it is reset next call and the
			// abandoned bytes are unreferenced) and deliver the leading elements.
			d.aus = d.aus[:auMark]
			return d.aus, nil
		}

		if br.pos >= len(payload)*8 {
			break // payload exhausted: the common single-element exit
		}
		if allZero(payload[br.pos/8:]) {
			break // trailing byte-alignment / RTP padding, not another element
		}
	}
	return d.aus, nil
}

// depacketizeInBandElement parses one in-band AudioMuxElement from br, appending
// its access units to d.aus (backed by d.inBandData). It reads the leading
// useSameStreamMux bit and, when 0, the inline StreamMuxConfig (retained);
// useSameStreamMux==1 requires a previously retained config. It leaves br
// byte-aligned at the element's end. On any error it returns the sentinel and
// leaves the partial appends for the caller to roll back; br is left wherever
// the failure occurred.
func (d *Depacketizer) depacketizeInBandElement(br *bitReader) error {
	useSameStreamMux, ok := br.read(1)
	if !ok {
		return ErrTruncated
	}
	if useSameStreamMux == 0 {
		smc, config, perr := parseStreamMuxConfigBits(br, d.ascBuf, false)
		if perr != nil {
			return perr
		}
		// config was packed into d.ascBuf's backing array. Recycle the previously
		// active buffer as the next parse's scratch and promote config to active, so
		// the two never share a backing array. A parse that fails above leaves d.asc
		// untouched, so the in-place mutation extractBitsInto performed on the
		// scratch buffer cannot corrupt the retained config.
		d.ascBuf = d.asc
		d.setConfig(smc, config)
	} else if !d.haveSMC {
		return ErrNoConfig
	}

	if err := d.checkSubFrames(); err != nil {
		return err
	}

	for range d.smc.numSubFrames + 1 {
		length := 0
		for {
			b, ok := br.read(8)
			if !ok {
				return ErrTruncated
			}
			length += int(b)
			if length > MaxMuxSlotBytes {
				return ErrPayloadOverflow
			}
			if b != 0xFF {
				break
			}
		}
		if br.pos+length*8 > len(br.buf)*8 {
			return ErrPayloadOverflow
		}

		start := len(d.inBandData)
		d.inBandData = appendBits(d.inBandData, br.buf, br.pos, length*8)
		data := d.inBandData[start:]
		br.pos += length * 8

		d.aus = append(d.aus, AU{Data: data, Samples: d.samples, SampleRate: d.sampleRate})
	}
	br.byteAlign()

	return nil
}
