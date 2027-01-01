package aac

import (
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/ggstaxx/ggau"
)

// Container chooses the container format written by a Writer.
type Container int

const (
	// Auto writes MP4 (.m4a) when the underlying io.Writer implements a usable
	// io.WriteSeeker, and an ADTS (.aac) stream otherwise.
	Auto Container = iota
	// MP4 writes an MP4 (.m4a) file with gapless metadata. It requires an
	// io.WriteSeeker.
	MP4
	// ADTS writes an ADTS (.aac) stream. It works with any io.Writer.
	ADTS
)

// Option configures a Writer.
type Option func(*Writer)

// As sets the container format written by a Writer. The default is Auto.
func As(c Container) Option { return func(w *Writer) { w.container = c } }

// Bitrate sets the target bitrate in bits per second. The platform encoder may
// round it to the nearest bitrate it supports for the given sample rate and
// channel count. Zero uses a default (64 kbps for mono, 128 kbps for stereo on
// macOS; Windows Media Foundation supports 44.1/48 kHz at 96/128/160/192 kbps).
func Bitrate(bps int) Option { return func(w *Writer) { w.bitrate = bps } }

// SkipGaps leaves lost frames out, so the file is shorter than the time it
// covers. By default they are encoded as silence.
func SkipGaps() Option { return func(w *Writer) { w.skipGaps = true } }

const (
	writerIdle = iota
	writerOpen
	writerClosed
)

type muxer interface {
	start(f ggau.Format, asc []byte, bitrate int) error
	writeUnit(unit []byte) error
	finish(leading, trailing, frames int64) error
}

// Writer encodes AAC-LC audio using the operating system's native encoder
// (AudioToolbox on macOS, Media Foundation on Windows). It implements
// ggau.Sink. On Windows, Media Foundation accepts 44.1 kHz and 48 kHz inputs
// only; on platforms without a supported system AAC encoder, Start returns
// ErrUnsupported.
//
// For MP4 output, w must be an io.WriteSeeker not opened in append mode (use
// As(ADTS) for append-only or non-seekable writers).
type Writer struct {
	w         io.Writer
	container Container
	bitrate   int
	skipGaps  bool

	format ggau.Format
	enc    packetEncoder
	mux    muxer
	state  int
	err    error
	ioErr  bool

	frames int64 // total input PCM frames accepted (including gap silence)
	units  int64 // total AAC access units emitted
	clean  []float32
	zero   []float32
}

var _ ggau.Sink = (*Writer)(nil)

// NewWriter creates a Writer that encodes AAC-LC audio to w. The caller still
// closes w after closing the Writer.
func NewWriter(w io.Writer, opts ...Option) *Writer {
	e := &Writer{w: w}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Start opens the platform AAC encoder and writes the container header.
func (e *Writer) Start(f ggau.Format) error {
	if e.state != writerIdle {
		return errors.New("aac: Start called twice")
	}
	if e.w == nil {
		return invalid("nil writer")
	}
	if e.container < Auto || e.container > ADTS {
		return unsupported("container %d", e.container)
	}
	if e.bitrate < 0 || int64(e.bitrate) > math.MaxUint32 {
		return invalid("bitrate %d out of range", e.bitrate)
	}
	if !f.Valid() {
		return fmt.Errorf("aac: %w", ggau.ErrFormat)
	}

	var seeker io.WriteSeeker
	var base int64
	if s, ok := e.w.(io.WriteSeeker); ok {
		if at, err := s.Seek(0, io.SeekCurrent); err == nil {
			seeker, base = s, at
		}
	}

	useMP4 := false
	switch e.container {
	case Auto:
		useMP4 = seeker != nil
	case MP4:
		if seeker == nil {
			return unsupported("MP4 requires an io.WriteSeeker")
		}
		useMP4 = true
	case ADTS:
		if sampleRateIndex(f.SampleRate) < 0 {
			return unsupported("ADTS sample rate %d Hz", f.SampleRate)
		}
	}

	bps := e.bitrate
	if bps == 0 {
		bps = defaultBitrate(f)
	}
	enc, err := newEncoder(f, bps)
	if err != nil {
		return err
	}

	var m muxer
	if useMP4 {
		m = newMP4Muxer(seeker, base)
	} else {
		m = newADTSMuxer(e.w)
	}
	if err := m.start(f, enc.config(), enc.bitrate()); err != nil {
		enc.close()
		return err
	}

	e.format = f
	e.enc = enc
	e.mux = m
	e.state = writerOpen
	return nil
}

// WriteBlock encodes any gap before b as silence (unless SkipGaps was set) and
// then encodes b.Samples. Non-finite samples become 0.
func (e *Writer) WriteBlock(b ggau.Block) error {
	if e.state != writerOpen {
		return fmt.Errorf("aac: %w", ggau.ErrClosed)
	}
	if e.err != nil {
		return e.err
	}
	if b.Gap > 0 && !e.skipGaps {
		if err := e.writeSilence(b.Gap); err != nil {
			e.err = err
			return err
		}
	}
	ch := e.format.Channels
	n := len(b.Samples) / ch * ch
	if n == 0 {
		return nil
	}
	pcm := e.sanitize(b.Samples[:n])
	if err := e.enc.encode(pcm, e.emit); err != nil {
		e.err = err
		return err
	}
	e.frames += int64(n / ch)
	return nil
}

func (e *Writer) emit(unit []byte) error {
	if err := e.mux.writeUnit(unit); err != nil {
		e.ioErr = true
		return err
	}
	e.units++
	return nil
}

func (e *Writer) writeSilence(frames int64) error {
	const chunk = 4096
	ch := e.format.Channels
	if len(e.zero) < chunk*ch {
		e.zero = make([]float32, chunk*ch)
	}
	for frames > 0 {
		n := min(frames, int64(chunk))
		if err := e.enc.encode(e.zero[:int(n)*ch], e.emit); err != nil {
			return err
		}
		e.frames += n
		frames -= n
	}
	return nil
}

// sanitize returns a slice identical to src except non-finite values are
// replaced by 0, without mutating src.
func (e *Writer) sanitize(src []float32) []float32 {
	dirty := false
	for _, v := range src {
		if v-v != 0 {
			dirty = true
			break
		}
	}
	if !dirty {
		return src
	}
	if cap(e.clean) < len(src) {
		e.clean = make([]float32, len(src))
	} else {
		e.clean = e.clean[:len(src)]
	}
	for i, v := range src {
		if v-v != 0 {
			v = 0
		}
		e.clean[i] = v
	}
	return e.clean
}

// Close flushes the encoder, completes the container, and releases native
// resources. It does not close the underlying io.Writer. Safe to call more
// than once, and safe to call even if Start was never called or failed.
func (e *Writer) Close() error {
	was := e.state
	e.state = writerClosed
	if was != writerOpen {
		return nil
	}
	defer func() {
		if e.enc != nil {
			e.enc.close()
			e.enc = nil
		}
	}()
	if e.err != nil {
		// Best-effort container finalization for already-written units when the
		// failure came from the encoder (not a broken output writer), so MP4
		// recordings written up to the failure remain playable.
		if !e.ioErr && e.units > 0 {
			all := e.units * aacFrameSize
			if err := e.mux.finish(0, 0, all); err != nil {
				return fmt.Errorf("aac: complete file: %w", err)
			}
		}
		return nil
	}
	leading, trailing, err := e.enc.flush(e.emit)
	if err != nil {
		return fmt.Errorf("aac: flush encoder: %w", err)
	}
	all := e.units * aacFrameSize
	if leading < 0 {
		leading = 0
	}
	if trailing < 0 {
		trailing = max(0, all-leading-e.frames)
	}
	if err := e.mux.finish(leading, trailing, e.frames); err != nil {
		return fmt.Errorf("aac: complete file: %w", err)
	}
	return nil
}
