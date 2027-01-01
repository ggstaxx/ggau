package aac

import (
	"context"
	"encoding/binary"
	"io"
	"iter"
	"math"
	"math/bits"
	"strconv"
	"strings"

	"github.com/gen2brain/aac"
)

const (
	// maxMovie is the size of the largest index of a file. It may have
	// pictures in it.
	maxMovie = 128 << 20
	// maxUnits is how many access units a file may have, over 4 days.
	maxUnits = 1 << 24
	// maxBoxes is how many boxes are looked at before the index is found.
	maxBoxes = 1 << 16
	// maxMissing is how many units may be too small to have audio or not in the
	// file. Each is played as silence, though it takes no room.
	maxMissing = 1000
	// minUnit is the size of the smallest unit that has a channel: 32 bits.
	minUnit = 4
	// maxGapless is the size of the largest iTunSMPB tag. They have 132 bytes.
	maxGapless = 512
)

// mp4 reads the access units of the first AAC track in an MP4 file
// (ISO 14496-12).
type mp4 struct {
	in      *input
	config  aac.Config
	offsets []int64
	sizes   []uint32
	told    int64 // how many units there were before the file was cut off
	at      int64 // the next unit
	unit    []byte

	timescale uint32 // of the track, in a second
	length    uint64 // of all units
	edits     []edit
	movie     uint32    // the timescale of the edits' lengths
	gapless   *[3]int64 // iTunes' delay, padding and length
}

// edit is a part of the track that is to be played.
type edit struct {
	length uint64
	start  int64
}

// box is a part of the file, or of another box.
type box struct {
	kind string
	body []byte
}

// boxes goes through the boxes in b. What is damaged ends it.
func boxes(b []byte) iter.Seq[box] {
	return func(yield func(box) bool) {
		for b := b; len(b) >= 8; {
			size, head := uint64(binary.BigEndian.Uint32(b)), uint64(8)
			switch size {
			case 0:
				size = uint64(len(b))
			case 1:
				if len(b) < 16 {
					return
				}
				size, head = binary.BigEndian.Uint64(b[8:]), 16
			}
			if size < head || size > uint64(len(b)) || !yield(box{string(b[4:8]), b[head:size]}) {
				return
			}
			b = b[size:]
		}
	}
}

// find returns the body of the first box at a path, or nil.
func find(b []byte, path ...string) []byte {
	for _, kind := range path {
		var in []byte
		for x := range boxes(b) {
			if x.kind == kind {
				in = x.body
				break
			}
		}
		if in == nil {
			return nil
		}
		b = in
	}
	return b
}

// table returns the entries of a box that has a count and then entries of some
// size, as many as there are.
func table(b []byte, size int) []byte {
	if len(b) < 8 {
		return nil
	}
	n := min(uint64(binary.BigEndian.Uint32(b[4:])), uint64((len(b)-8)/size))
	return b[8 : 8+int(n)*size]
}

// isMP4 reports whether a file that starts with head is an MP4 file. Old ones of
// QuickTime do not start with their type.
func isMP4(head []byte) bool {
	if len(head) < 8 {
		return false
	}
	switch string(head[4:8]) {
	case "ftyp", "moov", "mdat", "wide", "free", "skip":
		return true
	}
	return false
}

func readMP4(in *input) (*mp4, error) {
	base := in.at // the file may start later in what is read
	size, err := in.size()
	if err != nil {
		return nil, err
	}
	movie, err := readMovie(in, size)
	if err != nil {
		return nil, err
	}
	if find(movie, "mvex") != nil {
		// What is in the index, if anything, is only the first part.
		return nil, unsupported("a fragmented MP4 file")
	}
	f := &mp4{in: in}
	other := "" // the kind of audio there is instead
	for x := range boxes(movie) {
		if x.kind != "trak" {
			continue
		}
		if h := find(x.body, "mdia", "hdlr"); len(h) < 12 || string(h[8:12]) != "soun" {
			continue
		}
		stbl := find(x.body, "mdia", "minf", "stbl")
		n, changes := description(stbl)
		asc, kind := audioConfig(find(stbl, "stsd"), n)
		if asc == nil {
			other = kind
			continue
		}
		if changes {
			return nil, unsupported("a track that changes its format")
		}
		if f.config, err = aac.ParseConfig(asc); err != nil {
			return nil, err
		}
		if err := f.readTables(stbl, base, size); err != nil {
			return nil, err
		}
		if len(f.sizes) == 0 {
			return nil, invalid("an empty track")
		}
		f.readTimes(movie, x.body)
		_, err = f.seek(context.Background(), 0)
		return f, err
	}
	if other != "" {
		return nil, unsupported("%q audio", other)
	}
	return nil, invalid("no audio track")
}

// readMovie finds the box with the file's index and reads it.
func readMovie(in *input, size int64) ([]byte, error) {
	for range maxBoxes {
		var head [16]byte
		start := in.at
		if err := in.read(head[:8]); ended(err) {
			break
		} else if err != nil {
			return nil, err
		}
		n := uint64(binary.BigEndian.Uint32(head[:]))
		switch n {
		case 0:
			n = uint64(size - start)
		case 1:
			if err := in.read(head[8:]); ended(err) {
				return nil, invalid("cut off")
			} else if err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(head[8:])
		}
		if n < uint64(in.at-start) || n > uint64(size-start) {
			break
		}
		if string(head[4:8]) != "moov" {
			if err := in.seek(start + int64(n)); err != nil {
				return nil, err
			}
			continue
		}
		if n > maxMovie {
			return nil, unsupported("an index of %d bytes", n)
		}
		b := make([]byte, start+int64(n)-in.at)
		return b, in.read(b)
	}
	return nil, invalid("no index")
}

// description returns which of the sample descriptions is of the first units,
// counted from 1, and whether others have another one.
func description(stbl []byte) (n uint32, changes bool) {
	n = 1
	runs := table(find(stbl, "stsc"), 12)
	for i := 0; i < len(runs); i += 12 {
		x := max(1, binary.BigEndian.Uint32(runs[i+8:]))
		if i > 0 && x != n {
			return n, true
		}
		n = x
	}
	return n, false
}

// audioConfig returns the decoder's configuration from the nth sample
// description, or else what kind of audio it is of.
func audioConfig(stsd []byte, n uint32) (asc []byte, kind string) {
	if len(stsd) < 8 {
		return nil, ""
	}
	var entry box
	for x := range boxes(stsd[8:]) {
		if n--; n == 0 {
			entry = x
			break
		}
	}
	if entry.kind != "mp4a" || len(entry.body) < 28 {
		return nil, entry.kind
	}
	// QuickTime has longer ones.
	head := 28
	switch binary.BigEndian.Uint16(entry.body[8:]) {
	case 1:
		head += 16
	case 2:
		head += 36
	}
	if len(entry.body) < head {
		return nil, entry.kind
	}
	in := entry.body[head:]
	esds := find(in, "esds")
	if esds == nil {
		esds = find(in, "wave", "esds")
	}
	if len(esds) < 4 {
		return nil, entry.kind
	}
	return decoderInfo(esds[4:]), entry.kind
}

// decoderInfo finds the AudioSpecificConfig in a descriptor (ISO 14496-1,
// 7.2.6), or returns nil if it is not of AAC.
func decoderInfo(b []byte) []byte {
	for len(b) >= 2 {
		tag, size := b[0], 0
		b = b[1:]
		for i := 0; i < 4 && len(b) > 0; i++ {
			c := b[0]
			b = b[1:]
			size = size<<7 | int(c&0x7f)
			if c&0x80 == 0 {
				break
			}
		}
		size = min(size, len(b))
		switch tag {
		case 3: // the stream, which has the others in it
			if size < 3 {
				return nil
			}
			flags := b[2]
			skip := 3
			if flags&0x80 != 0 {
				skip += 2
			}
			if flags&0x40 != 0 && skip < size {
				skip += 1 + int(b[skip])
			}
			if flags&0x20 != 0 {
				skip += 2
			}
			b = b[min(skip, size):size]
		case 4: // the decoder, which has its configuration in it
			if size < 13 || b[0] != 0x40 && (b[0] < 0x66 || b[0] > 0x68) {
				return nil
			}
			b = b[13:size]
		case 5:
			if size == 0 {
				return nil
			}
			return b[:size]
		default:
			b = b[size:]
		}
	}
	return nil
}

// chunk is a number of units that follow each other in the file.
type chunk struct {
	at    int64
	units uint32
}

// chunks goes through the chunks of a track.
func chunks(stbl []byte) iter.Seq[chunk] {
	runs := table(find(stbl, "stsc"), 12)
	list, size := table(find(stbl, "stco"), 4), 4
	if list == nil {
		list, size = table(find(stbl, "co64"), 8), 8
	}
	return func(yield func(chunk) bool) {
		var c chunk
		runs := runs
		for i := 0; i < len(list); i += size {
			for len(runs) > 0 && binary.BigEndian.Uint32(runs) <= uint32(i/size+1) {
				c.units = binary.BigEndian.Uint32(runs[4:])
				runs = runs[12:]
			}
			if size == 4 {
				c.at = int64(binary.BigEndian.Uint32(list[i:]))
			} else {
				c.at = int64(min(binary.BigEndian.Uint64(list[i:]), math.MaxInt64/2))
			}
			if !yield(c) {
				return
			}
		}
	}
}

// readTables finds where each unit is. The file is from base to end.
func (f *mp4) readTables(stbl []byte, base, end int64) error {
	stsz := find(stbl, "stsz")
	if len(stsz) < 12 {
		if find(stbl, "stz2") != nil {
			return unsupported("compact sizes")
		}
		return invalid("no sizes")
	}
	same, count := binary.BigEndian.Uint32(stsz[4:]), int64(binary.BigEndian.Uint32(stsz[8:]))
	each := stsz[12:]
	if same == 0 {
		count = min(count, int64(len(each)/4))
	} else {
		count = min(count, (end-base)/int64(same))
	}
	// Take no memory for units that are in no chunk.
	var inChunks int64
	for c := range chunks(stbl) {
		if inChunks += int64(c.units); inChunks >= count {
			break
		}
	}
	if count = min(count, inChunks); count > maxUnits {
		return unsupported("%d access units", count)
	}
	if same == 0 { // otherwise there may be fewer than told
		f.offsets, f.sizes = make([]int64, 0, count), make([]uint32, 0, count)
	}
	var n, after int64 // units so far, and those after the end since the last one
	missing := 0
	for c := range chunks(stbl) {
		c.at = base + min(c.at, end-base) // it cannot overflow
		for range c.units {
			if n == count {
				break
			}
			size := same
			if same == 0 {
				size = binary.BigEndian.Uint32(each[4*n:])
			}
			n++
			if c.at+int64(size) > end {
				// The end of the file may be missing, and these with it.
				if after++; int64(missing)+after <= maxMissing {
					f.offsets, f.sizes = append(f.offsets, c.at), append(f.sizes, size)
				}
			} else {
				missing += int(min(after, maxMissing+1))
				after = 0
				if size < minUnit || size > maxUnit {
					missing++
				}
				if missing > maxMissing {
					return invalid("too many units are missing")
				}
				f.offsets, f.sizes = append(f.offsets, c.at), append(f.sizes, size)
			}
			c.at += int64(size)
		}
		if n == count {
			break
		}
	}
	f.told = int64(len(f.sizes))
	for len(f.sizes) > 0 && f.offsets[len(f.sizes)-1]+int64(f.sizes[len(f.sizes)-1]) > end {
		f.offsets, f.sizes = f.offsets[:len(f.sizes)-1], f.sizes[:len(f.sizes)-1]
	}

	if f.told > int64(len(f.sizes)) {
		f.told = int64(binary.BigEndian.Uint32(stsz[8:]))
	}

	left := uint32(len(f.sizes))
	for b := table(find(stbl, "stts"), 8); len(b) > 0 && left > 0; b = b[8:] {
		k := min(left, binary.BigEndian.Uint32(b))
		f.length += uint64(k) * uint64(binary.BigEndian.Uint32(b[4:]))
		left -= k
	}
	if left > 0 {
		f.length = 0
	}
	return nil
}

// readTimes finds what of the track is to be played.
func (f *mp4) readTimes(movie, trak []byte) {
	f.timescale = timescale(find(trak, "mdia", "mdhd"))
	f.movie = timescale(find(movie, "mvhd"))
	if b := find(trak, "edts", "elst"); len(b) > 0 {
		size := 12
		if b[0] == 1 {
			size = 20
		}
		for e := table(b, size); len(e) > 0; e = e[size:] {
			x := edit{uint64(binary.BigEndian.Uint32(e)), int64(int32(binary.BigEndian.Uint32(e[4:])))}
			if size == 20 {
				x = edit{binary.BigEndian.Uint64(e), int64(binary.BigEndian.Uint64(e[8:]))}
			}
			if x.start >= 0 && len(f.edits) < 2 { // others are pauses
				f.edits = append(f.edits, x)
			}
		}
	}
	meta := find(movie, "udta", "meta")
	if len(meta) < 4 {
		return
	}
	for x := range boxes(find(meta[4:], "ilst")) {
		if name, data := find(x.body, "name"), find(x.body, "data"); x.kind == "----" && len(name) > 4 && string(name[4:]) == "iTunSMPB" && len(data) > 8 && len(data) <= maxGapless {
			if f.gapless = parseGapless(string(data[8:])); f.gapless != nil {
				return
			}
		}
	}
}

func timescale(head []byte) uint32 {
	at := 12
	if len(head) > 0 && head[0] == 1 {
		at = 20
	}
	if len(head) < at+4 {
		return 0
	}
	return binary.BigEndian.Uint32(head[at:])
}

// parseGapless reads iTunes' delay, padding and length, or returns nil.
func parseGapless(s string) *[3]int64 {
	words := strings.Fields(s)
	if len(words) < 4 {
		return nil
	}
	var out [3]int64
	for i := range out {
		v, err := strconv.ParseInt(words[i+1], 16, 48)
		if err != nil || v < 0 {
			return nil
		}
		out[i] = v
	}
	return &out
}

// span tells where the audio starts and ends in the frames of all units. size
// is how many there are in one.
func (f *mp4) span(rate int, size int64) (first, end int64) {
	all := int64(len(f.sizes)) * size
	if g := f.gapless; g != nil && (g[2] > 0 || g[0]+g[1] > 0) {
		// HE-AAC may count at half the rate. The number of units tells, which
		// is also a check. In a short file both may fit: the one that leaves
		// out less is right.
		scales := []int64{2, 1}
		if rate == f.config.SampleRate {
			scales = scales[1:]
		}
		told := f.told * size
		for _, k := range scales {
			if sum := k * (g[0] + g[1] + g[2]); sum <= told && sum > told-2*size && k*g[0] <= all {
				return k * g[0], min(k*(g[0]+g[2]), all)
			}
		}
	}
	end = all
	if f.timescale == 0 {
		return 0, end
	}
	// The last unit may be told to be shorter.
	if n := scale(f.length, uint32(rate), f.timescale); n > all-size && n < all {
		end = n
	}
	if len(f.edits) == 0 {
		return 0, end
	}
	e := f.edits[0]
	if first = scale(uint64(e.start), uint32(rate), f.timescale); first >= end {
		return 0, end
	}
	if len(f.edits) == 1 && e.length > 0 && f.movie > 0 {
		// Its length is often in milliseconds: only take one that is shorter
		// by more than that.
		n := first + scale(e.length, uint32(rate), f.movie)
		if n+int64(rate)/int64(f.movie)+1 < end {
			end = n
		}
	}
	return first, end
}

// scale returns v*num/den, rounded, or less than all of a file if that is out
// of range.
func scale(v uint64, num, den uint32) int64 {
	hi, lo := bits.Mul64(v, uint64(num))
	lo, carry := bits.Add64(lo, uint64(den/2), 0)
	hi += carry
	if hi >= uint64(den) {
		return math.MaxInt64 / 4
	}
	q, _ := bits.Div64(hi, lo, uint64(den))
	return int64(min(q, math.MaxInt64/4))
}

func (f *mp4) next(ctx context.Context) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if f.at >= f.count() {
		return nil, 0, io.EOF
	}
	size := f.sizes[f.at]
	if size == 0 || size > maxUnit {
		f.at++
		return nil, 1, nil
	}
	if err := f.in.seek(f.offsets[f.at]); err != nil {
		return nil, 0, err
	}
	if cap(f.unit) < int(size) {
		f.unit = make([]byte, max(size, 4096))
	}
	b := f.unit[:size]
	err := f.in.read(b)
	if ended(err) {
		f.at++
		return nil, 1, nil // it points past the end
	}
	if err != nil {
		return nil, 0, err
	}
	f.at++
	return b, 1, nil
}

func (f *mp4) seek(_ context.Context, n int64) (int64, error) {
	f.at = n
	return n, f.in.seek(f.offsets[n])
}

func (f *mp4) count() int64 { return int64(len(f.sizes)) }

func (f *mp4) decode(dec *aac.Decoder, dst []float32, unit []byte) ([]float32, error) {
	return dec.Decode(dst, unit)
}
