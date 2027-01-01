// Package aac reads and writes AAC audio files: MP4 files (.m4a) and ADTS
// streams (.aac). A Reader implements ggau.Source, ggau.Seeker and ggau.Sized;
// it reads AAC-LC, HE-AAC and HE-AAC v2, and mixes files of 3 to 8 channels to
// two. A Writer implements ggau.Sink using the operating system's AAC-LC
// encoder (AudioToolbox on macOS, Media Foundation on Windows).
package aac

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/gen2brain/aac"

	"github.com/ggstaxx/ggau"
)

var (
	// ErrInvalid reports data that is not a usable AAC file.
	ErrInvalid = errors.New("invalid AAC file")

	// ErrUnsupported reports a valid file in a form this package does not
	// handle, or a seek in a stream that cannot seek.
	ErrUnsupported = ggau.ErrUnsupported
)

const (
	// maxUnit is the size of the largest access unit: 6144 bits for each of 8
	// channels, and some room for other data.
	maxUnit = 64 << 10
	// maxChannels is how many a file may have.
	maxChannels = 8
	// maxPack is how many units may come in one.
	maxPack = 4
	// probed is how many packs are decoded to learn the format. HE-AAC may
	// tell that it is that only in the units, and not in each of them.
	probed = 24
	// preroll is how many units are decoded and left out before the target of
	// a seek. Each overlaps with the one before.
	preroll = 2
	// prerollHE is that for HE-AAC, which needs a header that comes about
	// every half second.
	prerollHE = 32
)

// units are the access units of a file, each of which decodes to the same
// number of frames. They come in packs of 1 to maxPack.
type units interface {
	// next returns the next pack, valid until the next call, and how many
	// units it has. It is nil if it is damaged. The error is io.EOF at the
	// end. After a cancel it can be called again.
	next(ctx context.Context) (pack []byte, n int, err error)
	// seek goes to the pack that has a unit, by its number below count, and
	// returns the number of the first unit in it.
	seek(ctx context.Context, n int64) (int64, error)
	// count is how many units there are, -1 if it is unknown.
	count() int64
	// decode is the decoder's method for packs.
	decode(dec *aac.Decoder, dst []float32, pack []byte) ([]float32, error)
}

// Reader decodes an AAC file. It implements ggau.Source, ggau.Seeker and
// ggau.Sized.
type Reader struct {
	units    units
	seekable bool
	config   aac.Config
	dec      *aac.Decoder
	format   ggau.Format
	mix      [][2]float32 // of each channel, nil if they stay
	size     int64        // frames in a unit

	// The audio is from first to end, counted from the first unit. end is -1
	// if it is not known yet.
	first, end int64

	at   int64     // where the next pack starts
	from int64     // the next frame to return
	pcm  []float32 // a decoded pack
	out  []float32 // and mixed
	rest []float32 // what of it is not returned yet

	pos   int64
	atEOF bool
	err   error // sticky until a seek
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
)

// NewReader reads the headers of an AAC file from r. Seeking works if r is a
// usable io.Seeker, which an MP4 file needs in any case. The Reader never
// closes r.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	ctx := context.Background()
	in := newInput(r)
	head, err := in.br.Peek(8)
	if err != nil && err != io.EOF {
		return nil, classifyErr(err)
	}
	d := &Reader{seekable: in.s != nil, end: -1}
	var file *mp4
	if isMP4(head) {
		if !d.seekable {
			return nil, unsupported("an MP4 file from a reader that cannot seek")
		}
		if file, err = readMP4(in); err != nil {
			return nil, classifyErr(err)
		}
		d.units, d.config = file, file.config
	} else {
		s, err := newADTS(ctx, in)
		if err != nil {
			return nil, classifyErr(err)
		}
		d.units, d.config = s, s.config
	}
	if err := d.probe(ctx); err != nil {
		return nil, classifyErr(err)
	}
	if n := d.units.count(); n >= 0 {
		d.end = n * d.size
	}
	if file != nil {
		d.first, d.end = file.span(d.format.SampleRate, d.size)
	}
	d.from = d.first
	return d, nil
}

// probe learns from the first units what they decode to.
func (d *Reader) probe(ctx context.Context) error {
	dec, err := aac.NewDecoder(d.config)
	if err != nil {
		return err
	}
	good := false
	config := dec.Config() // as the units that could be decoded have it
	var last error
	for range probed {
		pack, _, err := d.units.next(ctx)
		if err == io.EOF || err == errJunk {
			break // what came before may do
		}
		if err != nil {
			return err
		}
		if pack == nil {
			continue
		}
		err = safeCall(func() error {
			d.pcm, err = d.units.decode(dec, d.pcm[:0], pack)
			return err
		})
		if err != nil {
			last = err
			if dec, err = renew(dec, config); err != nil {
				return err
			}
			continue
		}
		good, config = true, dec.Config()
	}
	if !good {
		if last != nil {
			return last
		}
		return invalid("no audio")
	}
	if !config.SBR {
		config = withoutSBR(config)
	}
	// A decoder that knows from the start gives the same for each unit.
	if d.dec, err = aac.NewDecoder(config); err != nil {
		return err
	}
	c := d.dec.Config()
	d.config = c
	if c.Channels < 1 || c.Channels > maxChannels {
		return unsupported("%d channels", c.Channels)
	}
	rate := c.SampleRate
	d.size = int64(c.FrameLength)
	if c.SBR && c.ExtSampleRate > 0 {
		if rate = c.ExtSampleRate; rate != c.SampleRate {
			d.size *= 2
		}
	}
	d.format = ggau.Format{SampleRate: rate, Channels: min(c.Channels, 2)}
	if !d.format.Valid() {
		return unsupported("%d Hz", rate)
	}
	d.mix = downmix(c.Channels, c.ChannelConfig)
	d.out = make([]float32, maxPack*d.size*int64(d.format.Channels))
	_, err = d.units.seek(ctx, 0)
	return err
}

// withoutSBR returns c for a decoder that leaves out the upper half of the
// spectrum, which HE-AAC adds, if units with it come later. It would give twice
// as much audio for them. c stays if it is of a form that this cannot say, such as
// one that lists its channels: then such units become silence.
func withoutSBR(c aac.Config) aac.Config {
	if c.ObjectType > 4 || c.ChannelConfig == 0 {
		return c
	}
	v := uint64(c.ObjectType)<<4 | 15 // the rate follows
	v = v<<24 | uint64(c.SampleRate)
	v = v<<4 | uint64(c.ChannelConfig)
	v <<= 3
	if c.FrameLength == 960 {
		v |= 4
	}
	v = v<<11 | 0x2b7 // an extension follows
	v = v<<5 | 5      // SBR
	v <<= 1 + 7       // not there, and then the end of the byte
	out, err := aac.ParseConfig(binary.BigEndian.AppendUint64(nil, v))
	if err != nil || out.SampleRate != c.SampleRate || out.Channels != c.Channels {
		return c
	}
	return out
}

// Format implements ggau.Source.
func (d *Reader) Format() ggau.Format { return d.format }

// Frames implements ggau.Sized. It is unknown for a non-seekable stream until
// the stream has ended.
func (d *Reader) Frames() (n int64, known bool) { return max(0, d.end-d.first), d.end >= 0 }

// CanSeek implements ggau.Seeker. It is true if the underlying reader can seek.
func (d *Reader) CanSeek() bool { return d.seekable }

// ReadFrames implements ggau.Source. ctx is checked between units. A unit that
// cannot be decoded becomes silence.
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
			if err := d.read(ctx); err == io.EOF {
				d.end = d.first + d.pos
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

// read puts what is to be heard of the next pack in d.rest, which may be
// nothing. The error is io.EOF at the end.
func (d *Reader) read(ctx context.Context) error {
	if d.end >= 0 && d.at >= d.end {
		return io.EOF
	}
	pack, n, err := d.units.next(ctx)
	if err != nil {
		return err
	}
	channels := d.config.Channels
	size := int64(n) * d.size
	want := int(size) * channels
	if pack != nil {
		err = safeCall(func() error {
			d.pcm, err = d.units.decode(d.dec, d.pcm[:0], pack)
			return err
		})
	}
	ch := d.format.Channels
	out := d.out[:int(size)*ch]
	if pack == nil || err != nil || len(d.pcm) != want || d.dec.Config().Channels != channels {
		clear(out)
		if d.dec, err = renew(d.dec, d.config); err != nil {
			return err
		}
	} else if d.mix == nil {
		copy(out, d.pcm)
	} else {
		clear(out)
		for i, v := range d.pcm {
			g := d.mix[i%channels]
			at := i / channels * 2
			out[at] += v * g[0]
			out[at+1] += v * g[1]
		}
	}
	for i, v := range out {
		if v-v != 0 {
			out[i] = 0
		}
	}

	start := d.at
	d.at += size
	from, to := max(d.from, start), d.at
	if d.end >= 0 {
		to = min(to, d.end)
	}
	if from >= to {
		return nil
	}
	d.from = to
	d.rest = out[int(from-start)*ch : int(to-start)*ch]
	return nil
}

// renew returns a decoder to go on with after a damaged unit. What the old one
// remembers does not belong to what comes next, and it may have taken over
// another form from the unit. It is returned as it is with an error.
func renew(dec *aac.Decoder, config aac.Config) (*aac.Decoder, error) {
	if dec.Config() == config {
		dec.Reset()
		return dec, nil
	}
	fresh, err := aac.NewDecoder(config)
	if err != nil {
		return dec, err
	}
	return fresh, nil
}

// SeekFrame implements ggau.Seeker. A frame past the end moves to the end. It
// fails with ErrUnsupported if the underlying reader cannot seek. After another
// error, a cancel on the way included, ReadFrames returns it until a seek
// succeeds.
func (d *Reader) SeekFrame(ctx context.Context, target int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !d.CanSeek() {
		return unsupported("seek in a stream")
	}
	if target < 0 {
		return errors.New("aac: seek to a negative frame")
	}
	d.err = nil
	d.rest = nil
	if frames, _ := d.Frames(); target >= frames {
		d.pos = frames
		d.atEOF = true
		return nil
	}
	d.atEOF = false
	before := int64(preroll)
	if d.config.SBR {
		before = prerollHE
	}
	to := d.first + target
	unit, err := d.units.seek(ctx, max(0, to/d.size-before))
	if err != nil {
		if ctx.Err() != nil {
			d.err = ctx.Err()
			return d.err
		}
		d.err = classifyErr(err)
		return d.err
	}
	d.dec.Reset()
	d.at, d.from, d.pos = unit*d.size, to, target
	return nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("aac: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("aac: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func classifyErr(err error) error {
	switch {
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrUnsupported):
		return err
	case errors.Is(err, aac.ErrUnsupported):
		return fmt.Errorf("aac: %w: %w", ErrUnsupported, err)
	}
	return fmt.Errorf("aac: %w: %w", ErrInvalid, err)
}

func safeCall(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = invalid("decoder panic: %v", r)
		}
	}()
	return fn()
}
