package ggau

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"time"
)

// Copy reads all frames from src and writes them to dst, closing dst before
// returning. dst is closed exactly once even if Start, ReadFrames, WriteBlock
// or ctx fails. Non-finite samples from src become 0.
//
// It returns the number of frames written to dst.
func Copy(ctx context.Context, dst Sink, src Source) (int64, error) {
	if dst == nil {
		return 0, errors.New("copy: nil sink")
	}
	if src == nil {
		_ = dst.Close()
		return 0, errors.New("copy: nil source")
	}
	f := src.Format()
	if err := f.check(); err != nil {
		_ = dst.Close()
		return 0, fmt.Errorf("copy: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = dst.Close()
		return 0, err
	}
	if err := dst.Start(f); err != nil {
		_ = dst.Close()
		return 0, fmt.Errorf("copy: %w", err)
	}

	buf := make([]float32, 4096*f.Channels)
	var written int64
	for dull := 0; ; {
		if err := ctx.Err(); err != nil {
			_ = dst.Close()
			return written, err
		}
		n, err := src.ReadFrames(ctx, buf)
		if n < 0 || n > len(buf)/f.Channels {
			_ = dst.Close()
			return written, fmt.Errorf("copy: source returned %d frames", n)
		}
		if n > 0 {
			dull = 0
			samples := buf[:n*f.Channels]
			clean(samples)
			if werr := dst.WriteBlock(Block{Samples: samples, Frame: written}); werr != nil {
				_ = dst.Close()
				return written, fmt.Errorf("copy: %w", werr)
			}
			written += int64(n)
		} else if err == nil {
			if dull++; dull == 100 {
				_ = dst.Close()
				return written, fmt.Errorf("copy: %w", io.ErrNoProgress)
			}
		}
		if err == io.EOF {
			if cerr := dst.Close(); cerr != nil {
				return written, fmt.Errorf("copy: %w", cerr)
			}
			return written, nil
		}
		if err != nil {
			_ = dst.Close()
			return written, fmt.Errorf("copy: %w", err)
		}
	}
}

// Convert returns a [Source] that converts src to format to. A zero SampleRate
// or Channels in to keeps the corresponding field of src.Format(). If to
// matches src.Format(), src is returned unchanged.
//
// The returned source implements [Seeker] and [Sized] (delegating to src when
// supported) and preserves [Live] if src implements it.
func Convert(src Source, to Format) (Source, error) {
	if src == nil {
		return nil, errors.New("convert: nil source")
	}
	in := src.Format()
	if err := in.check(); err != nil {
		return nil, fmt.Errorf("convert: %w", err)
	}
	if to.SampleRate == 0 {
		to.SampleRate = in.SampleRate
	}
	if to.Channels == 0 {
		to.Channels = in.Channels
	}
	if err := to.check(); err != nil {
		return nil, fmt.Errorf("convert: %w", err)
	}
	if to == in {
		return src, nil
	}

	rsCh := min(in.Channels, to.Channels)
	inFrames := 4096
	if to.SampleRate > in.SampleRate {
		// Cap input read size for large upsampling ratios so pending stays bounded.
		inFrames = max(16, 4096*in.SampleRate/to.SampleRate)
	}
	lv, isLive := src.(Live)
	cs := &convertedSource{
		src:   src,
		in:    in,
		out:   to,
		live:  isLive,
		conv:  newConverter(rsCh, in.SampleRate, to.SampleRate),
		inBuf: make([]float32, inFrames*in.Channels),
	}
	if isLive {
		return &liveConvertedSource{convertedSource: cs, live: lv}, nil
	}
	return cs, nil
}

type convertedSource struct {
	src     Source
	in, out Format
	live    bool
	conv    *converter
	inBuf   []float32
	monoBuf []float32
	pending []float32
	drained bool
	err     error
}

var (
	_ Source = (*convertedSource)(nil)
	_ Seeker = (*convertedSource)(nil)
	_ Sized  = (*convertedSource)(nil)
)

type liveConvertedSource struct {
	*convertedSource
	live Live
}

var _ Live = (*liveConvertedSource)(nil)

func (l *liveConvertedSource) MaxReadAhead() time.Duration { return l.live.MaxReadAhead() }

func (c *convertedSource) Format() Format { return c.out }

func (c *convertedSource) Frames() (int64, bool) {
	s, ok := c.src.(Sized)
	if !ok {
		return 0, false
	}
	n, known := s.Frames()
	if !known {
		return 0, false
	}
	return ceilRescale(n, c.in.SampleRate, c.out.SampleRate), true
}

func (c *convertedSource) CanSeek() bool {
	s, ok := c.src.(Seeker)
	return ok && s.CanSeek()
}

func (c *convertedSource) SeekFrame(ctx context.Context, frame int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s, ok := c.src.(Seeker)
	if !ok || !s.CanSeek() {
		return fmt.Errorf("convert: seek: %w", ErrUnsupported)
	}
	if frame < 0 {
		return errors.New("convert: seek to a negative frame")
	}

	var startIn, skipOut int64
	if c.conv.rs == nil {
		startIn = frame
	} else {
		g := gcdInt(c.in.SampleRate, c.out.SampleRate)
		num, den := int64(c.in.SampleRate/g), int64(c.out.SampleRate/g)
		blocks := frame / den
		if den <= 4096 && blocks <= math.MaxInt64/num {
			// Align to an exact integer input/output boundary and include filter
			// preroll so phase and waveform match sequential decoding.
			prerollIn := int64(math.Ceil(c.conv.rs.Delay()))
			prerollBlocks := (prerollIn + num - 1) / num
			maxPrerollBlocks := int64(4096) / den
			back := min(blocks, min(prerollBlocks, maxPrerollBlocks))
			startBlock := blocks - back
			startIn = startBlock * num
			skipOut = frame - startBlock*den
		} else {
			startIn = floorRescale(frame, c.out.SampleRate, c.in.SampleRate)
			startOut := ceilRescale(startIn, c.in.SampleRate, c.out.SampleRate)
			if frame > startOut {
				skipOut = frame - startOut
			}
		}
	}

	if err := s.SeekFrame(ctx, startIn); err != nil {
		return err
	}
	c.conv.reset()
	c.pending = c.pending[:0]
	c.drained = false
	c.err = nil
	if skipOut > 0 {
		if err := c.discard(ctx, skipOut); err != nil {
			return err
		}
	}
	return nil
}

func (c *convertedSource) discard(ctx context.Context, frames int64) error {
	ch := c.out.Channels
	for frames > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(c.pending) > 0 {
			avail := int64(len(c.pending) / ch)
			drop := min(avail, frames)
			c.pending = c.pending[int(drop)*ch:]
			frames -= drop
			continue
		}
		if c.drained {
			return nil
		}
		if c.err != nil {
			return c.err
		}
		want := int(min(frames, 4096))
		if err := c.fill(ctx, want); err != nil {
			if err == io.EOF {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.err = err
			if len(c.pending) > 0 {
				continue
			}
			return err
		}
	}
	return nil
}

func (c *convertedSource) ReadFrames(ctx context.Context, dst []float32) (n int, err error) {
	ch := c.out.Channels
	dst = dst[:len(dst)/ch*ch]
	for len(dst) >= ch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if len(c.pending) > 0 {
			k := copy(dst, c.pending) / ch
			c.pending = c.pending[k*ch:]
			dst = dst[k*ch:]
			n += k
			continue
		}
		if c.drained {
			return n, io.EOF
		}
		if c.err != nil {
			return n, c.err
		}
		if err := c.fill(ctx, len(dst)/ch); err != nil {
			if err == io.EOF {
				continue // drain may have placed tail samples into c.pending
			}
			if ctx.Err() != nil {
				return n, ctx.Err()
			}
			c.err = err
			if len(c.pending) > 0 {
				continue // deliver already-converted frames before returning c.err
			}
			return n, err
		}
	}
	return n, nil
}

func (c *convertedSource) fill(ctx context.Context, wantOut int) error {
	c.pending = c.pending[:0]
	inCh := c.in.Channels
	maxIn := len(c.inBuf) / inCh
	reqIn := maxIn
	if c.live {
		need := ceilRescale(int64(max(1, wantOut)), c.out.SampleRate, c.in.SampleRate)
		reqIn = max(1, min(maxIn, int(min(need, int64(maxIn)))))
	}
	buf := c.inBuf[:reqIn*inCh]
	for dull := 0; len(c.pending) == 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		got, err := c.src.ReadFrames(ctx, buf)
		if got < 0 || got > reqIn {
			return fmt.Errorf("convert: source returned %d frames", got)
		}
		if got > 0 {
			dull = 0
			in := buf[:got*inCh]
			clean(in)
			c.push(in)
		} else if err == nil {
			if dull++; dull == 100 {
				return io.ErrNoProgress
			}
		}
		if err == io.EOF {
			c.conv.drain(c.appendOut)
			c.drained = true
			return io.EOF
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.conv.drain(c.appendOut)
			return err
		}
	}
	return nil
}

func (c *convertedSource) push(in []float32) {
	if c.in.Channels == 2 && c.out.Channels == 1 {
		in = stereoToMono(&c.monoBuf, in)
	}
	c.conv.convert(in, c.appendOut)
}

func (c *convertedSource) appendOut(s []float32) {
	if len(s) == 0 {
		return
	}
	if c.in.Channels == 1 && c.out.Channels == 2 {
		base := len(c.pending)
		c.pending = slices.Grow(c.pending, len(s)*2)[:base+len(s)*2]
		dst := c.pending[base:]
		for i, v := range s {
			dst[2*i] = v
			dst[2*i+1] = v
		}
		return
	}
	c.pending = append(c.pending, s...)
}

// ConvertSink returns a [Sink] that converts audio to format to before writing
// to dst. A zero SampleRate or Channels in to keeps the corresponding field
// given to Start. Close flushes any buffered resampler output and closes dst
// exactly once, even if Start was not called or failed.
func ConvertSink(dst Sink, to Format) (Sink, error) {
	if dst == nil {
		return nil, errors.New("convert sink: nil sink")
	}
	if to.SampleRate != 0 && (to.SampleRate < 1000 || to.SampleRate > 768000) {
		return nil, fmt.Errorf("convert sink: %w: %d Hz", ErrFormat, to.SampleRate)
	}
	if to.Channels != 0 && (to.Channels < 1 || to.Channels > 2) {
		return nil, fmt.Errorf("convert sink: %w: %d channels", ErrFormat, to.Channels)
	}
	return &convertedSink{dst: dst, want: to}, nil
}

const (
	sinkIdle = iota
	sinkOpen
	sinkFailed
	sinkClosed
)

type sinkStamp struct {
	frame int64
	t     time.Time
}

type convertedSink struct {
	dst  Sink
	want Format

	in, out Format
	pass    bool
	conv    *converter
	state   int
	err     error

	started    bool
	inFrame    int64
	outFrame   int64
	pendingGap int64
	lastEpoch  int
	times      []sinkStamp
	cleanBuf   []float32
	monoBuf    []float32
	outBuf     []float32
}

var _ Sink = (*convertedSink)(nil)

func (s *convertedSink) Start(in Format) error {
	switch s.state {
	case sinkClosed:
		return fmt.Errorf("convert sink: %w", ErrClosed)
	case sinkOpen, sinkFailed:
		return errors.New("convert sink: Start called twice")
	}
	if err := in.check(); err != nil {
		return fmt.Errorf("convert sink: %w", err)
	}
	out := s.want
	if out.SampleRate == 0 {
		out.SampleRate = in.SampleRate
	}
	if out.Channels == 0 {
		out.Channels = in.Channels
	}
	if err := out.check(); err != nil {
		return fmt.Errorf("convert sink: %w", err)
	}
	if err := s.dst.Start(out); err != nil {
		s.state = sinkFailed
		return err
	}
	s.in = in
	s.out = out
	s.pass = in == out
	if !s.pass {
		s.conv = newConverter(min(in.Channels, out.Channels), in.SampleRate, out.SampleRate)
	}
	s.state = sinkOpen
	return nil
}

func (s *convertedSink) WriteBlock(b Block) error {
	if s.state != sinkOpen {
		return fmt.Errorf("convert sink: %w", ErrClosed)
	}
	if s.err != nil {
		return s.err
	}
	if s.pass {
		b.Samples = s.sanitizeCopy(b.Samples)
		if err := s.dst.WriteBlock(b); err != nil {
			s.err = err
		}
		return s.err
	}

	target := rescale(b.Frame, s.in.SampleRate, s.out.SampleRate)
	if !s.started {
		s.started = true
		s.outFrame = target
		s.lastEpoch = b.Epoch
		if b.Gap > 0 {
			s.pendingGap = rescale(b.Gap, s.in.SampleRate, s.out.SampleRate)
		}
	} else if b.Gap > 0 || b.Epoch != s.lastEpoch || b.Frame != s.inFrame {
		// Drain buffered audio before the discontinuity so filter state never
		// bleeds across a gap, epoch switch or frame jump.
		if err := s.drain(s.lastEpoch); err != nil {
			s.err = err
			return err
		}
		// If an earlier empty gap belonged to a different epoch, flush it first.
		if s.pendingGap > 0 && b.Epoch != s.lastEpoch {
			if err := s.flushPendingGap(s.lastEpoch); err != nil {
				s.err = err
				return err
			}
		}
		s.conv.reset()
		s.times = s.times[:0]
		if target > s.outFrame {
			s.pendingGap = addInt64(s.pendingGap, target-s.outFrame)
			s.outFrame = target
		} else if b.Frame < s.inFrame {
			// Explicit backwards frame jump: re-anchor without inventing a gap.
			s.outFrame = target
			s.pendingGap = 0
		}
		s.lastEpoch = b.Epoch
	}

	inCh := s.in.Channels
	frames := len(b.Samples) / inCh
	s.inFrame = addInt64(b.Frame, int64(frames))

	if !b.Time.IsZero() {
		if n := len(s.times); n > 0 && s.times[n-1].frame == target {
			s.times[n-1].t = b.Time
		} else {
			s.times = append(s.times, sinkStamp{frame: target, t: b.Time})
		}
	}

	if frames == 0 {
		return nil
	}

	in := s.sanitizeCopy(b.Samples[:frames*inCh])
	if s.in.Channels == 2 && s.out.Channels == 1 {
		in = stereoToMono(&s.monoBuf, in)
	}

	var writeErr error
	s.conv.convert(in, func(chunk []float32) {
		if writeErr != nil || len(chunk) == 0 {
			return
		}
		writeErr = s.emitChunk(chunk, b.Epoch)
	})
	if writeErr != nil {
		s.err = writeErr
		return writeErr
	}
	return nil
}

func (s *convertedSink) emitChunk(chunk []float32, epoch int) error {
	out := s.expandChannels(chunk)
	frames := int64(len(out) / s.out.Channels)
	blk := Block{
		Samples: out,
		Frame:   s.outFrame,
		Gap:     s.pendingGap,
		Time:    s.timeFor(s.outFrame),
		Epoch:   epoch,
	}
	s.pendingGap = 0
	s.outFrame = addInt64(s.outFrame, frames)
	return s.dst.WriteBlock(blk)
}

func (s *convertedSink) flushPendingGap(epoch int) error {
	blk := Block{
		Frame: s.outFrame,
		Gap:   s.pendingGap,
		Time:  s.timeFor(s.outFrame),
		Epoch: epoch,
	}
	s.pendingGap = 0
	return s.dst.WriteBlock(blk)
}

func (s *convertedSink) timeFor(outFrame int64) time.Time {
	if len(s.times) == 0 {
		return time.Time{}
	}
	drop := 0
	for drop+1 < len(s.times) && s.times[drop+1].frame <= outFrame {
		drop++
	}
	if drop > 0 {
		s.times = slices.Delete(s.times, 0, drop)
	}
	from := s.times[0]
	return from.t.Add(timeAt(outFrame-from.frame, s.out.SampleRate))
}

func (s *convertedSink) drain(epoch int) error {
	if s.conv == nil {
		return nil
	}
	var writeErr error
	s.conv.drain(func(chunk []float32) {
		if writeErr != nil || len(chunk) == 0 {
			return
		}
		writeErr = s.emitChunk(chunk, epoch)
	})
	return writeErr
}

func (s *convertedSink) expandChannels(chunk []float32) []float32 {
	if s.in.Channels == 1 && s.out.Channels == 2 {
		need := len(chunk) * 2
		if cap(s.outBuf) < need {
			s.outBuf = make([]float32, need)
		} else {
			s.outBuf = s.outBuf[:need]
		}
		for i, v := range chunk {
			s.outBuf[2*i] = v
			s.outBuf[2*i+1] = v
		}
		return s.outBuf
	}
	return chunk
}

func (s *convertedSink) sanitizeCopy(src []float32) []float32 {
	dirty := false
	for _, v := range src {
		if !(v > -1e9 && v < 1e9) {
			dirty = true
			break
		}
	}
	if !dirty {
		return src
	}
	if cap(s.cleanBuf) < len(src) {
		s.cleanBuf = make([]float32, len(src))
	} else {
		s.cleanBuf = s.cleanBuf[:len(src)]
	}
	for i, v := range src {
		if !(v > -1e9 && v < 1e9) {
			v = 0
		}
		s.cleanBuf[i] = v
	}
	return s.cleanBuf
}

func (s *convertedSink) Close() error {
	was := s.state
	s.state = sinkClosed
	if was == sinkClosed {
		return nil
	}
	var drainErr error
	if was == sinkOpen && !s.pass && s.err == nil {
		drainErr = s.drain(s.lastEpoch)
		if drainErr == nil && s.pendingGap > 0 {
			drainErr = s.flushPendingGap(s.lastEpoch)
		}
	}
	closeErr := s.dst.Close()
	return errors.Join(drainErr, closeErr)
}

func stereoToMono(dst *[]float32, src []float32) []float32 {
	frames := len(src) / 2
	if cap(*dst) < frames {
		*dst = make([]float32, frames)
	} else {
		*dst = (*dst)[:frames]
	}
	out := *dst
	for i := range frames {
		out[i] = float32(0.5 * (float64(src[2*i]) + float64(src[2*i+1])))
	}
	return out
}

func ceilRescale(frames int64, from, to int) int64 {
	if frames <= 0 {
		return 0
	}
	f, t := int64(from), int64(to)
	q, r := frames/f, frames%f
	if q > math.MaxInt64/t {
		return math.MaxInt64
	}
	rem := (r*t + f - 1) / f
	prod := q * t
	if rem > math.MaxInt64-prod {
		return math.MaxInt64
	}
	return prod + rem
}

func floorRescale(frames int64, from, to int) int64 {
	if frames <= 0 {
		return 0
	}
	f, t := int64(from), int64(to)
	q, r := frames/f, frames%f
	if q > math.MaxInt64/t {
		return math.MaxInt64
	}
	rem := (r * t) / f
	prod := q * t
	if rem > math.MaxInt64-prod {
		return math.MaxInt64
	}
	return prod + rem
}

func addInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func gcdInt(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
