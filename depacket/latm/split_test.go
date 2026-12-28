package latm

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"testing"
)

// auBytes returns n bytes that look like a coded access unit: nothing in them tells
// where they begin.
func auBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 0))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// element is one AudioMuxElement with a single access unit. A header of nil makes an
// out-of-band one, else it writes what comes ahead of the PayloadLengthInfo. other is the
// other data.
func element(header func(*bitWriter), au []byte, other ...byte) []byte {
	w := &bitWriter{}
	if header != nil {
		header(w)
	}
	n := len(au)
	for ; n >= 255; n -= 255 {
		w.write(255, 8)
	}
	w.write(uint64(n), 8)
	for _, b := range slices.Concat(au, other) {
		w.write(uint64(b), 8)
	}
	w.byteAlign()
	return w.bytes()
}

func sameMux(w *bitWriter) { w.write(1, 1) }

// packet is one step of a stream: what arrives and what comes of it.
type packet struct {
	payload []byte
	marker  bool
	time    uint32
	lost    bool   // packets are missing ahead of this one
	reset   bool   // another source begins with this one
	want    []byte // the access unit delivered, nil for none
	bad     bool   // it counts as malformed
}

// split puts el into packets of at most size bytes, the way FFmpeg, GStreamer and live555
// do: no header on a later one, one timestamp, and the marker on the last.
func split(el []byte, size int, time uint32, au []byte) []packet {
	var out []packet
	for len(el) > size {
		out = append(out, packet{payload: el[:size], time: time})
		el = el[size:]
	}
	return append(out, packet{payload: el, marker: true, time: time, want: au})
}

func TestSplitElement(t *testing.T) {
	t.Parallel()
	a, b := auBytes(1, 1500), auBytes(2, 1500)
	oob, inBand := Config{StreamMuxConfig: v1}, Config{MuxConfigPresent: true}
	elA, elB := element(nil, a), element(nil, b)
	whole := func(time uint32) packet {
		return packet{payload: element(nil, a[:300]), marker: true, time: time, want: a[:300]}
	}
	unmarked := func(time uint32, junk ...byte) packet {
		return packet{payload: append(element(nil, a[:300]), junk...), time: time, want: a[:300]}
	}
	lost := func(p packet) packet { p.lost = true; return p }
	bad := func(p packet) packet { p.want, p.bad = nil, true; return p }
	held := func(p packet) packet { p.want = nil; return p }
	endless := make([]packet, 80)
	for i := range endless {
		endless[i] = packet{payload: b[:1000], time: 1}
	}
	endless[0].payload = elA[:1000]
	endless[65].bad = true // the first one that would put it over MaxMuxSlotBytes
	endless[79].marker, endless[79].bad = true, true
	cut := func(time uint32) packet { return packet{payload: elA[:1000], time: time} }
	other := &bitWriter{} // another config, as the end of an element can look like one
	writeV3Header(other)
	other.write(200, 8)
	other.byteAlign()
	unsupported := split(append(buildInBandResendBadFrameLengthType(), a...), 1000, 1, nil)
	seeded := Config{MuxConfigPresent: true, StreamMuxConfig: v1}
	same := packet{payload: v5, marker: true, time: 3, want: []byte{0xAA, 0xBB, 0xCC}}
	// With 16 bits of other data, which read as an element of their own: whole, cut within
	// the other data, without the end of it, and whole after a loss.
	v1Other := []byte{0x40, 0x00, 0x24, 0x20, 0x3F, 0xE1, 0x00}
	otherData := func(header func(*bitWriter)) []packet {
		el := element(header, a, 1, 0xAA)
		whole := packet{payload: el, marker: true, want: a}
		return slices.Concat([]packet{whole}, split(el, len(el)-2, 1, a),
			[]packet{{payload: el[:len(el)-2], marker: true, time: 2, bad: true}, lost(whole)})
	}
	two, three, next := split(elA, 1000, 1, a), split(elA, 600, 1, a), split(elB, 1000, 2, b)

	for _, tc := range []struct {
		name    string
		cfg     Config
		packets []packet
	}{
		{"two packets", oob, slices.Concat(two, next)},
		{"three packets", oob, slices.Concat(three, []packet{whole(2)})},
		{"cut within the length", oob, []packet{{payload: elA[:3], time: 1}, {payload: elA[3:], marker: true, time: 1, want: a}}},
		{"in-band, config in the first packet", inBand,
			slices.Concat(split(element(writeV1HeaderInBand, a), 1000, 1, a), split(element(sameMux, b), 1000, 2, b))},

		// A tail that is left over ends at its marker and counts as malformed once.
		{"first packet lost", oob, []packet{whole(0), lost(bad(two[1])), next[0], next[1]}},
		{"first of three lost", oob, []packet{whole(0), lost(three[1]), bad(three[2]), whole(2)}},
		{"middle one lost", oob, []packet{three[0], lost(bad(three[2])), whole(2)}},
		{"last one lost, a whole one next", oob, []packet{two[0], lost(whole(2))}},
		{"last one lost, a split one next", oob, []packet{two[0], lost(next[0]), next[1]}},
		{"end and next start lost", oob, []packet{two[0], lost(bad(next[1])), whole(3)}},
		{"session begins with a tail", oob, []packet{bad(two[1]), next[0], next[1]}},
		{"first packet lost, zeros in the rest", oob, []packet{whole(0),
			lost(packet{payload: append(make([]byte, 20), 1, 0xC0), marker: true, time: 1, bad: true}), whole(2)}},
		{"another source", oob, []packet{two[0], {payload: two[1].payload, marker: true, time: 1, reset: true, bad: true}, whole(2)}},
		{"too large", oob, slices.Concat([]packet{whole(0)}, endless, []packet{whole(2)})},
		{"first packet too large", oob, []packet{whole(0),
			{payload: bytes.Repeat([]byte{255}, MaxMuxSlotBytes+1), time: 1, bad: true}, bad(two[1]), whole(2)}},
		{"empty last packet", oob, []packet{two[0], {marker: true, time: 1, bad: true}, whole(1)}},
		{"first packet lost, many short units in the rest", oob, []packet{whole(0),
			lost(packet{payload: bytes.Repeat([]byte{1, 0xAA}, MaxMuxElements+1), marker: true, time: 1, bad: true}), whole(2)}},
		{"first packet lost, an empty one next", oob, []packet{whole(0), lost(packet{time: 1, bad: true}), bad(two[1]), whole(2)}},
		{"in-band, first packet lost", seeded, []packet{same, lost(bad(split(element(sameMux, a), 1003, 1, a)[1])), same}},
		{"in-band, a tail like a config", seeded, []packet{same, lost(packet{payload: other.bytes(), marker: true, time: 4, bad: true}), same}},
		{"in-band, end of the element with the only config lost", inBand,
			[]packet{split(element(writeV1HeaderInBand, a), 1000, 1, nil)[0], lost(same)}},
		{"in-band, config not supported", seeded, []packet{same, unsupported[0], bad(unsupported[1]), same}},
		{"other data", Config{StreamMuxConfig: v1Other}, otherData(nil)},
		{"in-band, other data", Config{MuxConfigPresent: true, StreamMuxConfig: v1Other}, otherData(sameMux)},

		// No sender known does without the marker, but one that does keeps its audio.
		{"no marker", oob, []packet{unmarked(1), unmarked(2), lost(unmarked(4)), unmarked(5)}},
		{"no marker, junk behind every element", oob, []packet{whole(0), unmarked(1, 9, 9), lost(held(unmarked(3, 9, 9))), unmarked(4, 9, 9), unmarked(5, 9, 9)}},
		{"no marker, the end never comes", oob, []packet{held(two[0]), unmarked(2)}},
		{"no marker, one timestamp for all", oob, slices.Concat(endless[:66], []packet{unmarked(1), unmarked(1)})},
		{"no marker, no end ever comes", oob, []packet{cut(1), bad(cut(2)), bad(cut(3)), unmarked(4)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := New(tc.cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			for i, p := range tc.packets {
				if p.lost {
					d.DropPartial()
				}
				if p.reset {
					d.Reset()
				}
				aus, err := d.Depacketize(p.payload, p.marker, p.time)
				if (err != nil) != p.bad {
					t.Fatalf("packet %d: err = %v, want one: %v", i, err, p.bad)
				}
				var got []byte
				if len(aus) > 0 {
					got = aus[0].Data
				}
				if len(aus) > 1 || !bytes.Equal(got, p.want) {
					t.Fatalf("packet %d: delivered %d units, the first of %d bytes, want one of %d", i, len(aus), len(got), len(p.want))
				}
			}
		})
	}
}
