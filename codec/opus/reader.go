// Package opus reads and writes Ogg Opus audio files (RFC 7845). A Reader
// implements ggau.Source, ggau.Seeker and ggau.Sized; it mixes files of 3 to 8
// channels to two, and of files joined into one it reads the first. A Writer
// implements ggau.Sink in pure Go.
package opus

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/ggstaxx/ggau"
)

var (
	// ErrInvalid reports data that is not a usable Ogg Opus stream.
	ErrInvalid = errors.New("invalid Ogg Opus file")

	// ErrUnsupported reports a valid stream in a form this package does not
	// handle, or a seek in a stream that cannot seek.
	ErrUnsupported = ggau.ErrUnsupported
)

const (
	// rate is what all Opus decodes to, whatever was encoded.
	rate = 48000
	// maxFrames is the length of the longest packet, 120 ms.
	maxFrames = rate * 120 / 1000
	// preroll is how much is decoded and left out before the target of a seek,
	// for the decoder to settle. RFC 7845 asks for at least 80 ms, but some
	// music still differs then. 400 ms take about 2 ms to decode.
	preroll = rate * 400 / 1000
	// maxGap is the longest stretch of lost pages that is made up for. A page
	// that is further away has a wrong position.
	maxGap = rate * 60 * 10
	// maxFalse is how many damaged pages are borne with before the first
	// sound, as each can take long to check.
	maxFalse = 200
)

// Reader decodes an Ogg Opus stream at 48 kHz. It implements ggau.Source,
// ggau.Seeker and ggau.Sized.
//
// Positions in the file ("granules") count from an origin of its own. The
// audio is from first to end.
type Reader struct {
	pages  *pages
	serial uint32
	format ggau.Format
	gain   float32

	origin    int64 // granule before the first packet
	first     int64 // granule of frame 0, after the encoder's delay
	end       int64 // granule of the end, or -1 if not known yet
	dataStart int64 // offset of the first page with audio
	dataEnd   int64 // offset after the last one, if it can seek

	packets packets
	last    bool // no more pages
	dec     *streams
	granule int64     // of the next packet
	gap     int64     // frames lost before it
	from    int64     // granule of the next frame to return
	pcm     []float32 // a decoded packet
	rest    []float32 // what of pcm is not returned yet

	frames int64 // -1 if unknown
	pos    int64
	atEOF  bool
	err    error // sticky until a seek
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
)

// NewReader reads the headers of an Ogg Opus stream from r. Seeking works if r
// is a usable io.Seeker. The Reader never closes r.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	ctx := context.Background()
	d := &Reader{pages: newPages(r), end: -1, frames: -1}
	d.pages.limit = maxFalse
	if b, err := d.pages.br.Peek(4); err != nil && err != io.EOF {
		return nil, classifyErr(err)
	} else if string(b) != "OggS" {
		return nil, invalid("not an Ogg file")
	}
	skip, err := d.readHeaders(ctx)
	if err != nil {
		return nil, classifyErr(err)
	}
	d.pcm = make([]float32, maxFrames*d.format.Channels)

	// The first page tells where the granules start: not at 0 if the file was
	// cut out of a longer one.
	granule, err := d.fill(ctx)
	if err != nil && err != io.EOF {
		return nil, classifyErr(err)
	}
	granule = max(0, granule)
	for _, p := range d.packets.queue {
		granule -= int64(duration(p))
	}
	d.gap = 0
	if d.origin = max(0, granule); d.origin > math.MaxInt64/2 {
		return nil, invalid("starts at granule %d", d.origin)
	}
	d.first = d.origin + skip
	d.granule, d.from = d.origin, d.first

	if d.CanSeek() {
		if err := d.findEnd(ctx); err != nil {
			return nil, classifyErr(err)
		}
	}
	d.pages.limit = -1 // from here on it can be canceled
	return d, nil
}

// readHeaders reads up to the audio, and returns how many frames of that are
// to be left out.
func (d *Reader) readHeaders(ctx context.Context) (skip int64, err error) {
	// Pages that start streams come first. There may be other streams.
	for {
		p, err := d.pages.next(ctx)
		if err != nil {
			return 0, eofInvalid(err, "no Opus stream")
		}
		if p.flags&flagFirst == 0 {
			return 0, invalid("no Opus stream")
		}
		if len(p.body) >= 8 && string(p.body[:8]) == "OpusHead" {
			d.serial = p.serial
			if skip, err = d.parseHead(p.first()); err != nil {
				return 0, err
			}
			break
		}
	}
	// Then a packet with the tags, that ends its page. It can be large, with a
	// picture in it.
	for first := true; ; {
		p, err := d.pages.next(ctx)
		if err != nil {
			return 0, eofInvalid(err, "no end of the tags")
		}
		if p.serial != d.serial {
			continue
		}
		if p.flags&flagContinued == 0 && !(first && bytes.HasPrefix(p.body, []byte("OpusTags"))) {
			// The tags, or their end, are lost, and this is audio.
			d.dataStart = p.offset
			d.packets.seq = p.seq - 1
			d.pages.again = &p
			return skip, nil
		}
		first = false
		for _, n := range p.lacing {
			if n < 255 {
				d.dataStart = p.end
				d.packets.seq = p.seq
				return skip, nil
			}
		}
	}
}

func (d *Reader) parseHead(b []byte) (skip int64, err error) {
	if len(b) < 19 {
		return 0, invalid("short header")
	}
	if b[8]>>4 != 0 {
		return 0, unsupported("version %d", b[8])
	}
	ch := int(b[9])
	if ch == 0 {
		return 0, invalid("no channels")
	}
	count, coupled, mapping := 1, ch-1, []byte{0, 1}[:min(ch, 2)]
	switch family := b[18]; {
	case family > 1:
		return 0, unsupported("channel mapping %d", family)
	case family == 0 && ch > 2 || ch > 8:
		return 0, invalid("%d channels in mapping %d", ch, family)
	case family == 1:
		if len(b) < 21+ch {
			return 0, invalid("short header")
		}
		count, coupled, mapping = int(b[19]), int(b[20]), b[21:21+ch]
		if count == 0 || coupled > count {
			return 0, invalid("%d streams, %d of them of two channels", count, coupled)
		}
		if count+coupled > 255 {
			return 0, invalid("%d decoded channels", count+coupled)
		}
		if count > maxStreams {
			return 0, unsupported("%d streams, more than %d", count, maxStreams)
		}
		for _, at := range mapping {
			if at != 255 && int(at) >= count+coupled {
				return 0, invalid("no channel %d", at)
			}
		}
	}
	if d.dec, err = newStreams(count, coupled, mapping); err != nil {
		return 0, err
	}
	d.format = ggau.Format{SampleRate: rate, Channels: d.dec.channels}
	db := float64(int16(binary.LittleEndian.Uint16(b[16:]))) / 256
	d.gain = float32(math.Pow(10, db/20))
	return int64(binary.LittleEndian.Uint16(b[10:])), nil
}

// fill reads pages until packets are queued, and returns the granule after
// them. It notes in d.gap what was lost before them. The error is io.EOF if no
// more come. After a cancel it can be called again.
func (d *Reader) fill(ctx context.Context) (granule int64, err error) {
	for len(d.packets.queue) == 0 {
		if d.last {
			return 0, io.EOF
		}
		p, err := d.pages.next(ctx)
		if err != nil {
			return 0, err
		}
		if p.serial != d.serial {
			if p.flags&flagFirst != 0 {
				d.last = true // another file starts
			}
			continue
		}
		d.packets.add(p)
		granule = p.granule
		if p.flags&flagLast != 0 {
			d.last = true
			if d.end < 0 && p.granule >= 0 {
				d.end = p.granule // may be within the last packet
			}
		}
		if d.packets.lost && len(d.packets.queue) > 0 && p.granule >= 0 {
			d.packets.lost = false
			d.gap = d.lostBefore(p)
		}
	}
	return granule, nil
}

// lostBefore is how many frames are missing before the queued packets, which
// end in p.
func (d *Reader) lostBefore(p page) int64 {
	gap := p.granule - d.granule
	for _, b := range d.packets.queue {
		gap -= int64(duration(b))
	}
	if p.flags&flagLast != 0 {
		// The granule may be within the last packet. Whole packets are lost.
		if n := int64(duration(d.packets.queue[0])); n > 0 {
			gap = (gap + n - 1) / n * n
		}
	}
	if gap < 0 || gap > maxGap {
		return 0
	}
	return gap
}

// findEnd finds the last page, and with it the length. It comes back to where
// it was.
func (d *Reader) findEnd(ctx context.Context) error {
	back := d.pages.offset
	size, err := d.pages.s.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	// It is among the last bytes, or else something was put after it, which
	// takes reading it all.
	tail := max(d.dataStart, size-2*maxPage)
	joined, err := d.lastPage(ctx, tail)
	if err != nil {
		return err
	}
	if tail > d.dataStart && !joined && d.dataEnd > tail {
		if joined, err = d.goesBack(ctx, tail); err != nil {
			return err
		}
	}
	if tail > d.dataStart && (joined || d.dataEnd <= tail) {
		if _, err := d.lastPage(ctx, d.dataStart); err != nil {
			return err
		}
	}
	d.frames = max(0, d.end-d.first)
	return d.pages.seek(back)
}

// lastPage sets the end from the last page of the stream from an offset on, up
// to where another file starts. joined tells whether one does.
func (d *Reader) lastPage(ctx context.Context, from int64) (joined bool, err error) {
	d.end, d.dataEnd = d.origin, d.dataStart
	if err := d.pages.seek(from); err != nil {
		return false, err
	}
	for done := false; ; {
		p, err := d.pages.next(ctx)
		switch {
		case err == io.EOF:
			return false, nil
		case err != nil:
			return false, err
		case p.flags&flagFirst != 0:
			return true, nil
		case p.serial != d.serial || done:
			continue
		}
		if p.granule >= 0 {
			d.end, d.dataEnd = p.granule, p.end
		}
		if done = p.flags&flagLast != 0; done && from == d.dataStart {
			return false, nil
		}
	}
}

// goesBack reports whether a page of the stream before an offset comes later
// in time than the end that was found. Then that is the end of another file
// with the same serial number. It looks at half of the file, a quarter and so
// on: one of these is where the first file is further on than the second is at
// twice the distance, unless their bitrates are far apart. The first pages it
// looks at one by one.
func (d *Reader) goesBack(ctx context.Context, to int64) (bool, error) {
	later := d.end
	for size := (d.dataEnd - d.dataStart) / 2; size > maxPage; size /= 2 {
		p, err := d.pageFrom(ctx, d.dataStart+size, to)
		if err != nil {
			return false, err
		}
		if p.end == 0 {
			continue
		}
		if p.granule > later || p.flags&flagFirst != 0 {
			return true, nil
		}
		later = p.granule
	}
	if err := d.pages.seek(d.dataStart); err != nil {
		return false, err
	}
	for {
		p, err := d.pages.next(ctx)
		if err == io.EOF || err == nil && p.offset > d.dataStart+maxPage {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if p.flags&flagFirst != 0 {
			return true, nil
		}
	}
}

// Format implements ggau.Source.
func (d *Reader) Format() ggau.Format { return d.format }

// Frames implements ggau.Sized. It is unknown for a non-seekable stream until
// the stream has ended.
func (d *Reader) Frames() (n int64, known bool) { return max(0, d.frames), d.frames >= 0 }

// CanSeek implements ggau.Seeker. It is true if the underlying reader can seek.
func (d *Reader) CanSeek() bool { return d.pages.s != nil }

// ReadFrames implements ggau.Source. ctx is checked between packets. A packet
// that cannot be decoded becomes silence.
func (d *Reader) ReadFrames(ctx context.Context, dst []float32) (n int, err error) {
	ch := d.format.Channels
	dst = dst[:len(dst)/ch*ch]
	for len(dst) > 0 {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if d.atEOF {
			return n, io.EOF
		}
		if d.err != nil {
			return n, d.err
		}
		if len(d.rest) == 0 {
			if err := d.decode(ctx); err == io.EOF {
				d.frames = d.pos
				d.atEOF = true
			} else if ctx.Err() != nil {
				return n, ctx.Err()
			} else if err != nil {
				d.err = classifyErr(err)
			}
			continue
		}
		k := copy(dst, d.rest)
		dst, d.rest = dst[k:], d.rest[k:]
		n += k / ch
		d.pos += int64(k / ch)
	}
	return n, nil
}

// decode puts what is to be heard of the next packet in d.rest, which may be
// nothing. In place of lost packets it puts silence. The error is io.EOF at the
// end.
func (d *Reader) decode(ctx context.Context) error {
	if d.end >= 0 && d.granule >= d.end {
		return io.EOF
	}
	if d.gap == 0 {
		if _, err := d.fill(ctx); err != nil {
			return err
		}
	}
	if d.gap > 0 {
		n := int(min(d.gap, maxFrames))
		if d.gap -= int64(n); d.gap == 0 {
			// What the decoder remembers is from before.
			if err := d.dec.reset(); err != nil {
				return err
			}
		}
		pcm := d.pcm[:n*d.format.Channels]
		clear(pcm)
		d.put(pcm)
		return nil
	}
	packet := d.packets.pop()
	n := duration(packet)
	if n == 0 {
		d.packets.lost = true // for how long, the next page tells
		return nil
	}
	ch := d.format.Channels
	pcm := d.pcm[:n*ch]
	err := safeCall(func() error {
		return d.dec.decode(packet, n, d.pcm)
	})
	if err != nil {
		clear(pcm)
		if err := d.dec.reset(); err != nil {
			return err
		}
	}
	for i, v := range pcm {
		// The conversion keeps the product and the check apart: fused into one
		// operation they would find any number not finite.
		if v = float32(v * d.gain); v-v != 0 {
			v = 0
		}
		pcm[i] = v
	}
	d.put(pcm)
	return nil
}

// put moves on by pcm, and leaves in d.rest what of it is to be heard.
func (d *Reader) put(pcm []float32) {
	ch := d.format.Channels
	start := d.granule
	d.granule += int64(len(pcm) / ch)
	from, to := max(d.from, start), d.granule
	if d.end >= 0 {
		to = min(to, d.end)
	}
	if from >= to {
		return
	}
	d.from = to
	d.rest = pcm[int(from-start)*ch : int(to-start)*ch]
}

// SeekFrame implements ggau.Seeker. A frame past the end moves to the end. It
// fails with ErrUnsupported if the underlying reader cannot seek.
func (d *Reader) SeekFrame(ctx context.Context, target int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !d.CanSeek() {
		return unsupported("seek in a stream")
	}
	if target < 0 {
		return errors.New("opus: seek to a negative frame")
	}
	d.err = nil
	d.rest = nil
	if target >= d.frames {
		d.pos = d.frames
		d.atEOF = true
		return nil
	}
	d.atEOF = false
	if err := d.jump(ctx, d.first+target); err != nil {
		if ctx.Err() != nil {
			d.err = ctx.Err()
			return d.err
		}
		d.err = classifyErr(err)
		return d.err
	}
	d.pos = target
	return nil
}

// jump gets ready to decode a little before a granule, and to return what is
// from there on.
func (d *Reader) jump(ctx context.Context, to int64) error {
	// Look for the last page that ends early enough, halving where it can be.
	want := to - preroll
	at, granule := int64(-1), d.origin
	lo, hi := d.dataStart, d.dataEnd
	for want > d.origin && lo < hi {
		if err := ctx.Err(); err != nil {
			return err
		}
		mid := lo
		if hi-lo > maxPage {
			mid = lo + (hi-lo)/2
		}
		p, err := d.pageFrom(ctx, mid, hi)
		if err != nil {
			return err
		}
		switch {
		case p.end > 0 && p.granule <= want:
			at, granule = p.offset, p.granule
			lo = p.end
		case mid == lo:
			hi = lo // no page is left
		default:
			hi = mid
		}
	}

	d.packets.reset()
	d.last = false
	d.gap = 0
	d.granule, d.from = granule, to
	if at < 0 {
		if err := d.pages.seek(d.dataStart); err != nil {
			return err
		}
	} else {
		// Its last packet may go on in the page after it.
		if err := d.pages.seek(at); err != nil {
			return err
		}
		p, err := d.pages.next(ctx)
		if err != nil {
			return err
		}
		d.packets.add(p)
		d.packets.queue, d.packets.lost = nil, false
	}
	return d.dec.reset()
}

// pageFrom returns the first page of the stream in [from, to) that has a
// granule, or a zero page.
func (d *Reader) pageFrom(ctx context.Context, from, to int64) (page, error) {
	if err := d.pages.seek(from); err != nil {
		return page{}, err
	}
	for {
		p, err := d.pages.next(ctx)
		if err == io.EOF || err == nil && p.offset >= to {
			return page{}, nil
		}
		if err != nil {
			return page{}, err
		}
		if p.serial == d.serial && p.granule >= 0 {
			return p, nil
		}
	}
}

// duration reads a packet's length in frames from its start (RFC 6716, section
// 3.1). It is 0 if that is malformed.
func duration(p []byte) int {
	if len(p) == 0 {
		return 0
	}
	const ms = rate / 1000
	var size int
	switch c := int(p[0] >> 3); {
	case c < 12: // SILK
		size = [4]int{10, 20, 40, 60}[c&3] * ms
	case c < 16: // hybrid
		size = [2]int{10, 20}[c&1] * ms
	default: // CELT
		size = 120 << (c & 3)
	}
	count := 1
	switch p[0] & 3 {
	case 1, 2:
		count = 2
	case 3:
		if len(p) < 2 {
			return 0
		}
		count = int(p[1] & 0x3f)
	}
	if size *= count; size > maxFrames {
		return 0
	}
	return size
}

func eofInvalid(err error, what string) error {
	if err == io.EOF {
		return invalid("%s", what)
	}
	return err
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("opus: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("opus: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func classifyErr(err error) error {
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnsupported) {
		return err
	}
	return fmt.Errorf("opus: %w: %w", ErrInvalid, err)
}

func safeCall(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = invalid("decoder panic: %v", r)
		}
	}()
	return fn()
}
