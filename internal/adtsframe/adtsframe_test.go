package adtsframe

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/tphakala/go-audio-stream/internal/adts"
)

// The test frames use one fixed configuration, AAC-LC / 44100 Hz / stereo, whose
// synthesized AudioSpecificConfig is the well-known 0x1210.
const (
	aacProfile    = 1 // AAC-LC: audioObjectType 2
	aacSRIdx      = 4 // 44100 Hz
	aacChanCfg    = 2 // stereo
	aacSampleRate = 44100
)

// adtsHeaderFull hand-encodes an ADTS header (7 bytes, or 9 with a CRC) for the
// given fields, with buffer_fullness and the flag bits left 0. It is the test's
// own encoder so a header reads as fields, not a byte blob.
func adtsHeaderFull(profile, srIdx, chanCfg, frameLen, nrdb int, crc bool) []byte {
	hlen := adts.MinHeaderLen
	if crc {
		hlen = adts.CRCHeaderLen
	}
	b := make([]byte, hlen)
	b[0] = 0xFF
	b[1] = 0xF0 // syncword low nibble (1111) + layer 00
	if !crc {
		b[1] |= 0x01 // protection_absent
	}
	b[2] = byte(profile&0x03)<<6 | byte(srIdx&0x0F)<<2 | byte((chanCfg>>2)&0x01)
	b[3] = byte(chanCfg&0x03)<<6 | byte((frameLen>>11)&0x03)
	b[4] = byte((frameLen >> 3) & 0xFF)
	b[5] = byte((frameLen & 0x07) << 5)
	b[6] = byte(nrdb & 0x03)
	return b
}

// adtsFrameN builds one ADTS frame (7-byte header, no CRC) of total length
// 7+payloadLen with number_of_raw_data_blocks = nrdb, its payload filled with
// marker so a test can assert delivery order. It returns the whole frame and the
// access unit (the payload) the framer should deliver for a single-block frame.
func adtsFrameN(marker byte, payloadLen, nrdb int) (frame, au []byte) {
	frameLen := adts.MinHeaderLen + payloadLen
	frame = adtsHeaderFull(aacProfile, aacSRIdx, aacChanCfg, frameLen, nrdb, false)
	for range payloadLen {
		frame = append(frame, marker)
	}
	return frame, frame[adts.MinHeaderLen:]
}

// adtsFrame builds a single-block ADTS frame.
func adtsFrame(marker byte, payloadLen int) (frame, au []byte) {
	return adtsFrameN(marker, payloadLen, 0)
}

// adtsFrameCRC builds a single-block ADTS frame with a 9-byte CRC-protected
// header. The access unit begins after the 9-byte header.
func adtsFrameCRC(marker byte, payloadLen int) (frame, au []byte) {
	frameLen := adts.CRCHeaderLen + payloadLen
	frame = adtsHeaderFull(aacProfile, aacSRIdx, aacChanCfg, frameLen, 0, true)
	for range payloadLen {
		frame = append(frame, marker)
	}
	return frame, frame[adts.CRCHeaderLen:]
}

// drainAll pulls every access unit the framer can currently yield, copying each
// out of the aliased buffer.
func drainAll(s *Stream) [][]byte {
	var out [][]byte
	for {
		data, _, ok := s.NextFrame()
		if !ok {
			break
		}
		out = append(out, bytes.Clone(data))
	}
	return out
}

// adtsFrames concatenates n single-block frames, each with a distinct payload
// marker, and returns the concatenated stream plus the access units the framer
// should deliver in order.
func adtsFrames(n, payloadLen int) (stream []byte, aus [][]byte) {
	aus = make([][]byte, n)
	for i := range n {
		frame, au := adtsFrame(byte(i+1), payloadLen)
		aus[i] = au
		stream = append(stream, frame...)
	}
	return stream, aus
}

func TestStreamDeliversAllFramesInOrder(t *testing.T) {
	stream, aus := adtsFrames(4, 33)
	s := NewStream(1024)
	s.Feed(stream)
	s.SetEOF()
	got := drainAll(s)
	if len(got) != len(aus) {
		t.Fatalf("delivered %d AUs, want %d", len(got), len(aus))
	}
	for i := range aus {
		if !bytes.Equal(got[i], aus[i]) {
			t.Errorf("AU %d mismatch", i)
		}
	}
	if s.GapCount() != 0 {
		t.Errorf("GapCount = %d, want 0 for a clean stream", s.GapCount())
	}
}

func TestStreamFrameDuration(t *testing.T) {
	f, _ := adtsFrame(1, 40)
	s := NewStream(64)
	s.Feed(f)
	s.SetEOF()
	_, dur, ok := s.NextFrame()
	if !ok {
		t.Fatal("no frame delivered")
	}
	want := time.Duration(adts.SamplesPerFrame) * time.Second / time.Duration(aacSampleRate)
	if dur != want {
		t.Errorf("duration = %v, want %v", dur, want)
	}
}

func TestStreamDropsMultiBlockFrame(t *testing.T) {
	f1, au1 := adtsFrame(1, 20)
	f2, _ := adtsFrameN(2, 20, 2) // 3 raw data blocks
	f3, au3 := adtsFrame(3, 20)
	s := NewStream(0)
	s.Feed(append(append(bytes.Clone(f1), f2...), f3...))
	s.SetEOF()
	got := drainAll(s)
	if len(got) != 2 || !bytes.Equal(got[0], au1) || !bytes.Equal(got[1], au3) {
		t.Fatalf("delivered %d AUs, want the two single-block AUs (multi-block dropped)", len(got))
	}
	if s.GapCount() != 1 {
		t.Errorf("GapCount = %d, want 1 for the dropped multi-block frame", s.GapCount())
	}
}

func TestStreamStripsCRCHeader(t *testing.T) {
	f1, au1 := adtsFrameCRC(1, 30)
	f2, au2 := adtsFrameCRC(2, 30)
	s := NewStream(0)
	s.Feed(append(bytes.Clone(f1), f2...))
	s.SetEOF()
	got := drainAll(s)
	if len(got) != 2 || !bytes.Equal(got[0], au1) || !bytes.Equal(got[1], au2) {
		t.Fatalf("CRC frames: got %d AUs, want 2 with the 9-byte header stripped", len(got))
	}
	if len(got[0]) != 30 {
		t.Errorf("CRC AU length = %d, want 30 (header and CRC stripped)", len(got[0]))
	}
}

func TestStreamRejectsFalseSync(t *testing.T) {
	decoy := adtsHeaderFull(aacProfile, aacSRIdx, aacChanCfg, 14, 0, false)
	decoy = append(decoy, make([]byte, 14-adts.MinHeaderLen)...) // pad to the claimed 14 bytes
	f, au := adtsFrame(3, 40)
	body := append(append(bytes.Clone(decoy), make([]byte, 4)...), f...)
	s := NewStream(0)
	s.Feed(body)
	s.SetEOF()
	got := drainAll(s)
	if len(got) != 1 || !bytes.Equal(got[0], au) {
		t.Fatalf("got %d AUs, want 1 real AU (the false sync rejected)", len(got))
	}
	if s.GapCount() == 0 {
		t.Error("GapCount = 0, want > 0 for the rejected false sync")
	}
}

func TestStreamBuffersAcrossFeeds(t *testing.T) {
	// Feed one byte at a time so every frame straddles a feed boundary.
	stream, aus := adtsFrames(3, 40)
	s := NewStream(0)
	got := make([][]byte, 0, len(aus))
	for _, b := range stream {
		s.Feed([]byte{b})
		got = append(got, drainAll(s)...)
	}
	s.SetEOF()
	got = append(got, drainAll(s)...)
	if len(got) != len(aus) {
		t.Fatalf("byte-by-byte delivery: got %d AUs, want %d", len(got), len(aus))
	}
	for i := range aus {
		if !bytes.Equal(got[i], aus[i]) {
			t.Errorf("AU %d mismatch under cross-feed buffering", i)
		}
	}
}

// A frame was received with the feed that completed it, not with the one that
// confirmed it.
func TestReceivedAt(t *testing.T) {
	a, _ := adtsFrame(1, 40)
	b, _ := adtsFrame(2, 40)
	for _, tc := range []struct {
		name  string
		feeds [][]byte // the i-th is received at second i
		eof   bool
		want  []int64
	}{
		{"confirmed by the next feed", [][]byte{a, slices.Concat(b, a[:adts.MinHeaderLen])}, false, []int64{0, 1}},
		{"confirmed two feeds later", [][]byte{a, b[:3], b[3:]}, true, []int64{0, 2}},
		{"completed by the next feed", [][]byte{a[:20], slices.Concat(a[20:], b)}, true, []int64{1, 1}},
		{"held back until the end", [][]byte{a, b[:3]}, true, []int64{0}},
		{"part of a feed left over each time", [][]byte{
			slices.Concat(a, b, a[:6]),
			slices.Concat(a[6:], b, a[:6]),
			slices.Concat(a[6:], b),
		}, true, []int64{0, 0, 1, 1, 2, 2}},
		// The header claims more than the feed holds, so the whole frames behind it
		// come out only once the next feed has shown that it was a false sync.
		{"whole frames behind a false sync", [][]byte{
			slices.Concat(adtsHeaderFull(aacProfile, aacSRIdx, aacChanCfg, 200, 0, false), a, b),
			slices.Concat(a, b, a, b),
		}, true, []int64{0, 0, 1, 1, 1, 1}},
		// The same at the end of the stream, where no feed can show it.
		{"whole frames behind a false sync at the end", [][]byte{
			slices.Concat(adtsHeaderFull(aacProfile, aacSRIdx, aacChanCfg, 2000, 0, false), a, b),
			a,
		}, true, []int64{0, 0, 1}},
		// Garbage follows the held frame, so it was a false sync.
		{"a false sync held back", [][]byte{a, slices.Concat(make([]byte, adts.MinHeaderLen), b)}, true, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStream(0)
			var got []int64
			drain := func() {
				for {
					if _, _, ok := s.NextFrame(); !ok {
						return
					}
					got = append(got, s.ReceivedAt().Unix())
				}
			}
			for i, p := range tc.feeds {
				// In pieces with the same time, as the packets of a TS segment come.
				for piece := range slices.Chunk(p, 16) {
					s.FeedAt(piece, time.Unix(int64(i), 0))
					drain()
					s.Compact()
					// Marks for bytes that are gone would pile up on a stream without frames.
					if len(s.marks) > len(s.buf) {
						t.Errorf("%d marks for %d buffered bytes", len(s.marks), len(s.buf))
					}
				}
			}
			if tc.eof {
				s.SetEOF()
				drain()
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("frames received at %v s, want %v s", got, tc.want)
			}
		})
	}
}

// A header at the end of the stream can claim more bytes than are left. When it is
// false, or its frame was cut off, the whole frames behind it are still delivered if a
// header behind them or the end confirms them.
// When it is the last frame, nothing is, and it counts once.
func TestStreamTail(t *testing.T) {
	frame, _ := adtsFrame(9, 40)
	stream, aus := adtsFrames(5, 40)
	// Longer than any tail here, so nothing follows it that could tell more.
	long, _ := adtsFrame(7, 2000)
	cut := long[:100]
	otherRate := slices.Concat(adtsHeaderFull(aacProfile, aacSRIdx+1, aacChanCfg, len(frame), 0, false), frame[adts.MinHeaderLen:])
	for _, tc := range []struct {
		name  string
		first int // whole frames ahead of the tail
		tail  []byte
		want  [][]byte
		gaps  uint64
	}{
		{"false header, 5 frames", 2, slices.Concat(cut[:adts.MinHeaderLen], stream), aus, 1},
		{"cut frame, 5 frames, cut frame", 2, slices.Concat(cut, stream, cut), aus, 2},
		{"cut frame, one frame at the very end", 2, slices.Concat(cut, stream[:len(frame)]), aus[:1], 1},
		// Nothing confirms the frame, neither a header behind it nor the end.
		{"cut frame, one frame, 3 bytes", 2, slices.Concat(cut, frame, frame[:3]), nil, 1},
		{"cut frame with a header in its payload", 2, slices.Concat(cut, frame[:adts.MinHeaderLen], make([]byte, 60)), nil, 1},
		{"cut frame, one frame of another rate at the very end", 2, slices.Concat(cut, otherRate), nil, 1},
		{"cut frame alone", 0, cut, nil, 1},
		{"cut frame, one frame, none before", 0, slices.Concat(cut, frame), nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStream(0)
			s.Feed(slices.Concat(slices.Repeat(frame, tc.first), tc.tail))
			s.SetEOF()
			got := drainAll(s)
			s.Finish()
			if len(got) < tc.first || !slices.EqualFunc(got[tc.first:], tc.want, bytes.Equal) {
				t.Errorf("delivered %d access units, want %d and then %d", len(got), tc.first, len(tc.want))
			}
			if s.GapCount() != tc.gaps {
				t.Errorf("GapCount = %d, want %d", s.GapCount(), tc.gaps)
			}
		})
	}
}

// Before the end of the stream a frame that is not whole yet is waited for, also when
// its payload looks like frames.
func TestStreamWaitsForWholeFrame(t *testing.T) {
	payload, _ := adtsFrames(3, 40)
	frame := slices.Concat(adtsHeaderFull(aacProfile, aacSRIdx, aacChanCfg, adts.MinHeaderLen+len(payload)+50, 0, false), payload, make([]byte, 50))
	s := NewStream(0)
	s.Feed(frame[:len(frame)-50])
	if got := drainAll(s); len(got) != 0 {
		t.Fatalf("delivered %d access units before the frame was whole, want 0", len(got))
	}
	s.Feed(frame[len(frame)-50:])
	s.SetEOF()
	if got := drainAll(s); len(got) != 1 || !bytes.Equal(got[0], frame[adts.MinHeaderLen:]) {
		t.Errorf("delivered %d access units, want the whole one", len(got))
	}
}

// Garbage costs the sync, so a frame that comes with it waits for a header behind it.
func TestStreamHoldsFrameBehindGarbage(t *testing.T) {
	stream, _ := adtsFrames(2, 40)
	s := NewStream(0)
	s.Feed(stream)
	if got := drainAll(s); len(got) != 2 {
		t.Fatalf("delivered %d access units, want 2", len(got))
	}
	s.Feed(slices.Concat(make([]byte, 20), stream[:len(stream)/2]))
	if got := drainAll(s); len(got) != 0 {
		t.Errorf("delivered %d access units behind garbage, want 0 until a header confirms it", len(got))
	}
}

func TestStreamRejectsEmptyFrame(t *testing.T) {
	f1, _ := adtsFrame(1, 0) // frameLen == MinHeaderLen
	f2, _ := adtsFrame(2, 0)
	s := NewStream(0)
	s.Feed(append(bytes.Clone(f1), f2...))
	s.SetEOF()
	if got := drainAll(s); len(got) != 0 {
		t.Fatalf("delivered %d AUs from zero-length frames, want 0 (empty frames rejected)", len(got))
	}
}

func TestStreamCompactPreservesPartialFrame(t *testing.T) {
	// A frame delivered, then a partial frame left in the buffer: Compact must
	// slide the partial to the front so the next feed completes it.
	f1, au1 := adtsFrame(1, 20)
	f2, au2 := adtsFrame(2, 20)
	s := NewStream(0)
	s.Feed(f1)
	s.Feed(f2[:10]) // partial second frame
	got := drainAll(s)
	if len(got) != 1 || !bytes.Equal(got[0], au1) {
		t.Fatalf("got %d AUs before completion, want the first only", len(got))
	}
	s.Compact()
	s.Feed(f2[10:]) // rest of the second frame
	s.SetEOF()
	got = drainAll(s)
	if len(got) != 1 || !bytes.Equal(got[0], au2) {
		t.Fatalf("got %d AUs after completion, want the second", len(got))
	}
}

func TestStreamTagBehindFrame(t *testing.T) {
	stream, aus := adtsFrames(3, 40)
	frame := len(stream) / 3
	tag := func(magic string) []byte { return append([]byte(magic), make([]byte, 125)...) }
	otherRate := bytes.Clone(stream)
	for i := range 3 {
		copy(otherRate[i*frame:], adtsHeaderFull(aacProfile, aacSRIdx+1, aacChanCfg, frame, 0, false))
	}
	for _, tc := range []struct {
		name string
		body []byte
		want [][]byte
		gaps uint64
	}{
		// A tag at the end leaves a short tail, which counts as a second gap.
		{"ID3v1 at the end", slices.Concat(stream, tag("TAG")), aus, 2},
		{"APE at the end", slices.Concat(stream, tag("APETAGEX")), aus, 2},
		{"ID3v2 between frames", slices.Concat(stream, tag("ID3"), stream), slices.Concat(aus, aus), 1},
		{"behind a false header, not synced", slices.Concat(stream[:7], make([]byte, frame-7), tag("TAG"), stream), aus, 2},
		{"no tag, another rate", slices.Concat(stream, otherRate), slices.Concat(aus[:2], aus), 2},
		{"no tag, a frame cut short", slices.Concat(stream[:2*frame+20], stream), slices.Concat(aus[:2], aus), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStream(0)
			s.Feed(tc.body)
			s.SetEOF()
			got := drainAll(s)
			s.Finish()
			if !slices.EqualFunc(got, tc.want, bytes.Equal) || s.GapCount() != tc.gaps {
				t.Errorf("delivered %d access units with %d gaps, want %d with %d", len(got), s.GapCount(), len(tc.want), tc.gaps)
			}
		})
	}
}
