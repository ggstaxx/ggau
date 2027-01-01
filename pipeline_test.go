package ggau_test

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

type captureSink struct {
	format   ggau.Format
	samples  []float32
	blocks   []ggau.Block
	started  int
	closed   int
	startErr error
	writeErr error
	closeErr error
}

func (s *captureSink) Start(f ggau.Format) error {
	s.started++
	s.format = f
	return s.startErr
}

func (s *captureSink) WriteBlock(b ggau.Block) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	cp := b
	cp.Samples = append([]float32(nil), b.Samples...)
	s.blocks = append(s.blocks, cp)
	s.samples = append(s.samples, b.Samples...)
	return nil
}

func (s *captureSink) Close() error {
	s.closed++
	return s.closeErr
}

type sliceSource struct {
	format   ggau.Format
	samples  []float32
	pos      int
	seekable bool
	readErr  error
	stalled  bool
}

func (s *sliceSource) Format() ggau.Format { return s.format }

func (s *sliceSource) Frames() (int64, bool) {
	return int64(len(s.samples) / s.format.Channels), true
}

func (s *sliceSource) CanSeek() bool { return s.seekable }

func (s *sliceSource) SeekFrame(ctx context.Context, frame int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.seekable {
		return ggau.ErrUnsupported
	}
	total := len(s.samples) / s.format.Channels
	s.pos = int(min(max(frame, 0), int64(total)))
	return nil
}

func (s *sliceSource) ReadFrames(ctx context.Context, dst []float32) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.stalled {
		return 0, nil
	}
	if s.readErr != nil {
		return 0, s.readErr
	}
	ch := s.format.Channels
	total := len(s.samples) / ch
	if s.pos >= total {
		return 0, io.EOF
	}
	n := min(len(dst)/ch, total-s.pos)
	copy(dst[:n*ch], s.samples[s.pos*ch:(s.pos+n)*ch])
	s.pos += n
	if s.pos >= total {
		return n, io.EOF
	}
	return n, nil
}

type liveSliceSource struct {
	*sliceSource
	ahead time.Duration
}

func (l *liveSliceSource) MaxReadAhead() time.Duration { return l.ahead }

func makeSine(rate, ch, frames int, freq float64) []float32 {
	out := make([]float32, frames*ch)
	for i := range frames {
		v := float32(0.5 * math.Sin(2*math.Pi*freq*float64(i)/float64(rate)))
		for c := range ch {
			out[i*ch+c] = v
		}
	}
	return out
}

func signalSNRDB(ref, got []float32, trim int) float64 {
	n := min(len(ref), len(got))
	if n <= 2*trim {
		return 0
	}
	var sig, noise float64
	for i := trim; i < n-trim; i++ {
		r := float64(ref[i])
		d := r - float64(got[i])
		sig += r * r
		noise += d * d
	}
	if noise == 0 {
		return 200
	}
	return 10 * math.Log10(sig/noise)
}

func TestCopySuccessAndErrors(t *testing.T) {
	ctx := context.Background()
	f := ggau.Format{SampleRate: 48000, Channels: 2}

	// Normal copy with NaN/Inf sanitization.
	src := &sliceSource{
		format:  f,
		samples: []float32{float32(math.NaN()), float32(math.Inf(-1)), 0.25, -0.5, 0.75, 0.5},
	}
	dst := &captureSink{}
	n, err := ggau.Copy(ctx, dst, src)
	if err != nil || n != 3 {
		t.Fatalf("Copy = (%d, %v), want (3, nil)", n, err)
	}
	if dst.started != 1 || dst.closed != 1 || dst.format != f {
		t.Fatalf("sink state: started=%d closed=%d format=%v", dst.started, dst.closed, dst.format)
	}
	if dst.samples[0] != 0 || dst.samples[1] != 0 || dst.samples[2] != 0.25 || dst.samples[5] != 0.5 {
		t.Fatalf("samples = %v", dst.samples)
	}

	// Nil sink / nil source / invalid format.
	if _, err := ggau.Copy(ctx, nil, src); err == nil {
		t.Fatal("Copy(nil sink) succeeded")
	}
	dst = &captureSink{}
	if _, err := ggau.Copy(ctx, dst, nil); err == nil || dst.closed != 1 {
		t.Fatalf("Copy(nil src): err=%v closed=%d", err, dst.closed)
	}

	// Start error closes dst once.
	wantErr := errors.New("boom")
	dst = &captureSink{startErr: wantErr}
	if _, err := ggau.Copy(ctx, dst, &sliceSource{format: f}); !errors.Is(err, wantErr) || dst.closed != 1 {
		t.Fatalf("Start error: err=%v closed=%d", err, dst.closed)
	}

	// WriteBlock error closes dst once.
	dst = &captureSink{writeErr: wantErr}
	if _, err := ggau.Copy(ctx, dst, &sliceSource{format: f, samples: []float32{1, 2}}); !errors.Is(err, wantErr) || dst.closed != 1 {
		t.Fatalf("WriteBlock error: err=%v closed=%d", err, dst.closed)
	}

	// ReadFrames error closes dst once.
	dst = &captureSink{}
	if _, err := ggau.Copy(ctx, dst, &sliceSource{format: f, readErr: wantErr}); !errors.Is(err, wantErr) || dst.closed != 1 {
		t.Fatalf("ReadFrames error: err=%v closed=%d", err, dst.closed)
	}

	// Close error is returned.
	dst = &captureSink{closeErr: wantErr}
	if _, err := ggau.Copy(ctx, dst, &sliceSource{format: f, samples: []float32{1, 2}}); !errors.Is(err, wantErr) || dst.closed != 1 {
		t.Fatalf("Close error: err=%v closed=%d", err, dst.closed)
	}

	// Stalled source fails with io.ErrNoProgress and closes dst once.
	dst = &captureSink{}
	if _, err := ggau.Copy(ctx, dst, &sliceSource{format: f, stalled: true}); !errors.Is(err, io.ErrNoProgress) || dst.closed != 1 {
		t.Fatalf("stalled: err=%v closed=%d", err, dst.closed)
	}

	// Canceled context closes dst once.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	dst = &captureSink{}
	if _, err := ggau.Copy(cctx, dst, &sliceSource{format: f, samples: []float32{1, 2}}); !errors.Is(err, context.Canceled) || dst.closed != 1 {
		t.Fatalf("canceled: err=%v closed=%d", err, dst.closed)
	}
}

func TestConvertSource(t *testing.T) {
	ctx := context.Background()

	// Pass-through when format already matches (including zero fields).
	raw := &sliceSource{format: ggau.Format{SampleRate: 48000, Channels: 2}}
	same, err := ggau.Convert(raw, ggau.Format{})
	if err != nil || same != raw {
		t.Fatalf("pass-through Convert returned (%T, %v), want original source", same, err)
	}

	// Invalid arguments.
	if _, err := ggau.Convert(nil, ggau.Format{}); err == nil {
		t.Fatal("Convert(nil) succeeded")
	}
	if _, err := ggau.Convert(raw, ggau.Format{Channels: 3}); !errors.Is(err, ggau.ErrFormat) {
		t.Fatalf("bad target format: got %v", err)
	}

	// Live interface is preserved ONLY when underlying source is Live.
	nonLive, err := ggau.Convert(raw, ggau.Format{SampleRate: 44100})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := nonLive.(ggau.Live); ok {
		t.Fatal("non-live source became Live")
	}
	liveSrc := &liveSliceSource{sliceSource: raw, ahead: 20 * time.Millisecond}
	liveConv, err := ggau.Convert(liveSrc, ggau.Format{SampleRate: 44100})
	if err != nil {
		t.Fatal(err)
	}
	if lv, ok := liveConv.(ggau.Live); !ok || lv.MaxReadAhead() != 20*time.Millisecond {
		t.Fatalf("Live not preserved: ok=%v", ok)
	}

	// Stereo -> Mono exact average.
	stSrc := &sliceSource{
		format:  ggau.Format{SampleRate: 48000, Channels: 2},
		samples: []float32{1.0, 0.0, 0.5, -0.5, -1.0, -1.0},
	}
	monoSrc, err := ggau.Convert(stSrc, ggau.Format{Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	sink := &captureSink{}
	n, err := ggau.Copy(ctx, sink, monoSrc)
	if err != nil || n != 3 {
		t.Fatalf("stereo->mono Copy = (%d, %v)", n, err)
	}
	wantMono := []float32{0.5, 0.0, -1.0}
	for i, w := range wantMono {
		if sink.samples[i] != w {
			t.Fatalf("mono[%d] = %v, want %v", i, sink.samples[i], w)
		}
	}

	// Rate + channel conversion (44.1 kHz mono -> 48 kHz stereo) with SNR and seek.
	in := makeSine(44100, 1, 22050, 440)
	src := &sliceSource{
		format:   ggau.Format{SampleRate: 44100, Channels: 1},
		samples:  in,
		seekable: true,
	}
	conv, err := ggau.Convert(src, ggau.Format{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	if sz, ok := conv.(ggau.Sized); !ok {
		t.Fatal("converted source does not implement Sized")
	} else if frames, known := sz.Frames(); !known || frames != 24000 {
		t.Fatalf("Frames = (%d, %v), want (24000, true)", frames, known)
	}

	sink = &captureSink{}
	n, err = ggau.Copy(ctx, sink, conv)
	if err != nil {
		t.Fatal(err)
	}
	if n != 24000 {
		t.Fatalf("copied %d frames, want 24000", n)
	}
	ref := makeSine(48000, 2, 24000, 440)
	if snr := signalSNRDB(ref, sink.samples, 256*2); snr < 60 {
		t.Fatalf("44.1k->48k SNR = %.1f dB, want >= 60 dB", snr)
	}

	// Seek to midpoint and read tail.
	sk := conv.(ggau.Seeker)
	if !sk.CanSeek() {
		t.Fatal("CanSeek = false")
	}
	if err := sk.SeekFrame(ctx, 12000); err != nil {
		t.Fatalf("SeekFrame: %v", err)
	}
	tailSink := &captureSink{}
	tailN, err := ggau.Copy(ctx, tailSink, conv)
	if err != nil || tailN != 12000 {
		t.Fatalf("tail Copy = (%d, %v), want (12000, nil)", tailN, err)
	}
	if snr := signalSNRDB(ref[12000*2:], tailSink.samples, 256*2); snr < 60 {
		t.Fatalf("after seek SNR = %.1f dB, want >= 60 dB", snr)
	}
}

func TestConvertSinkAndTee(t *testing.T) {
	ctx := context.Background()

	// Invalid arguments.
	if _, err := ggau.ConvertSink(nil, ggau.Format{}); err == nil {
		t.Fatal("ConvertSink(nil) succeeded")
	}
	if _, err := ggau.ConvertSink(&captureSink{}, ggau.Format{Channels: 4}); !errors.Is(err, ggau.ErrFormat) {
		t.Fatalf("bad channels: got %v", err)
	}

	// Close without Start must still close inner sink exactly once.
	inner := &captureSink{}
	cs, err := ggau.ConvertSink(inner, ggau.Format{SampleRate: 48000})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if inner.closed != 1 {
		t.Fatalf("inner closed %d times, want 1", inner.closed)
	}

	// Tee combining native-rate sink + converted 48 kHz mono sink.
	rawSink := &captureSink{}
	mono48 := &captureSink{}
	convSink, err := ggau.ConvertSink(mono48, ggau.Format{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	in := makeSine(44100, 2, 22050, 440)
	src := &sliceSource{format: ggau.Format{SampleRate: 44100, Channels: 2}, samples: in}
	if _, err := ggau.Copy(ctx, ggau.Tee(rawSink, convSink), src); err != nil {
		t.Fatalf("Copy(Tee): %v", err)
	}
	if rawSink.format != (ggau.Format{SampleRate: 44100, Channels: 2}) {
		t.Fatalf("rawSink format = %v", rawSink.format)
	}
	if mono48.format != (ggau.Format{SampleRate: 48000, Channels: 1}) {
		t.Fatalf("mono48 format = %v", mono48.format)
	}
	if len(mono48.samples) != 24000 {
		t.Fatalf("mono48 frames = %d, want 24000", len(mono48.samples))
	}
	ref := makeSine(48000, 1, 24000, 440)
	if snr := signalSNRDB(ref, mono48.samples, 256); snr < 60 {
		t.Fatalf("ConvertSink SNR = %.1f dB, want >= 60 dB", snr)
	}

	// Gaps and Epoch preservation without mutating caller's Samples.
	gapDst := &captureSink{}
	gapConv, err := ggau.ConvertSink(gapDst, ggau.Format{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := gapConv.Start(ggau.Format{SampleRate: 24000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	blk1 := []float32{float32(math.NaN()), 0.5, 0.5, 0.5}
	if err := gapConv.WriteBlock(ggau.Block{Samples: blk1, Frame: 0, Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	if !math.IsNaN(float64(blk1[0])) {
		t.Fatal("ConvertSink mutated caller's Samples")
	}
	blk2 := makeSine(24000, 1, 2400, 440)
	if err := gapConv.WriteBlock(ggau.Block{Samples: blk2, Frame: 1204, Gap: 1200, Epoch: 2}); err != nil {
		t.Fatal(err)
	}
	if err := gapConv.Close(); err != nil {
		t.Fatal(err)
	}
	var totalGap int64
	sawEpoch2 := false
	for _, b := range gapDst.blocks {
		totalGap += b.Gap
		if b.Epoch == 2 {
			sawEpoch2 = true
		}
	}
	if totalGap < 2300 || totalGap > 2500 {
		t.Fatalf("rescaled gap = %d, want ~2400", totalGap)
	}
	if !sawEpoch2 {
		t.Fatal("epoch 2 not propagated")
	}
}

func TestHomunPipelineConvertAndCopy(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		inRate := t.Draw("inRate", gen.OneOf(16000, 22050, 44100, 48000))
		outRate := t.Draw("outRate", gen.OneOf(16000, 22050, 44100, 48000))
		inCh := t.Draw("inCh", gen.IntRange(1, 2))
		outCh := t.Draw("outCh", gen.IntRange(1, 2))
		frames := t.Draw("frames", gen.IntRangeEdges(0, 4000, 0, 1, 17, 512, 2048))

		inFmt := ggau.Format{SampleRate: inRate, Channels: inCh}
		outFmt := ggau.Format{SampleRate: outRate, Channels: outCh}
		inSamples := makeSine(inRate, inCh, frames, 440)

		// Path A: Convert(src) -> Copy -> sinkA
		srcA := &sliceSource{format: inFmt, samples: inSamples}
		convSrc, err := ggau.Convert(srcA, outFmt)
		if err != nil {
			t.Fatalf("Convert: %v", err)
		}
		sinkA := &captureSink{}
		nA, err := ggau.Copy(t.Context(), sinkA, convSrc)
		if err != nil {
			t.Fatalf("Copy A: %v", err)
		}

		// Path B: src -> Copy -> ConvertSink(sinkB)
		srcB := &sliceSource{format: inFmt, samples: inSamples}
		sinkB := &captureSink{}
		convSink, err := ggau.ConvertSink(sinkB, outFmt)
		if err != nil {
			t.Fatalf("ConvertSink: %v", err)
		}
		if _, err := ggau.Copy(t.Context(), convSink, srcB); err != nil {
			t.Fatalf("Copy B: %v", err)
		}

		t.Always("sinkA_closed_once", sinkA.closed == 1)
		t.Always("sinkB_closed_once", sinkB.closed == 1)
		t.Always("same_format", sinkA.format == outFmt && sinkB.format == outFmt)
		t.Always("same_output_len", int64(len(sinkA.samples)/outCh) == nA && len(sinkA.samples) == len(sinkB.samples))
		if sz, ok := convSrc.(ggau.Sized); ok {
			gotFrames, known := sz.Frames()
			t.Always("sized_matches_actual", known && gotFrames == nA)
		}
		for i := range sinkA.samples {
			if math.Abs(float64(sinkA.samples[i]-sinkB.samples[i])) > 1e-6 {
				t.Fatalf("sample %d mismatch: source=%v sink=%v", i, sinkA.samples[i], sinkB.samples[i])
			}
		}
	}, homun.WithChecks(50))
}

type maxReadTrackingLiveSource struct {
	*sliceSource
	ahead    time.Duration
	maxAsk   int
	totalAsk int
}

func (l *maxReadTrackingLiveSource) MaxReadAhead() time.Duration { return l.ahead }

func (l *maxReadTrackingLiveSource) ReadFrames(ctx context.Context, dst []float32) (int, error) {
	ask := len(dst) / l.format.Channels
	if ask > l.maxAsk {
		l.maxAsk = ask
	}
	l.totalAsk += ask
	return l.sliceSource.ReadFrames(ctx, dst)
}

type partialErrSource struct {
	format  ggau.Format
	samples []float32
	err     error
	done    bool
}

func (s *partialErrSource) Format() ggau.Format { return s.format }

func (s *partialErrSource) ReadFrames(_ context.Context, dst []float32) (int, error) {
	if s.done {
		return 0, s.err
	}
	s.done = true
	ch := s.format.Channels
	n := min(len(dst)/ch, len(s.samples)/ch)
	copy(dst[:n*ch], s.samples[:n*ch])
	return n, s.err
}

func TestConvertLiveBoundedReadAheadAndPartialErr(t *testing.T) {
	ctx := context.Background()

	// Live source must NOT be over-read by 4096 frames when caller asks for 20 ms.
	in := makeSine(44100, 1, 44100, 440)
	live := &maxReadTrackingLiveSource{
		sliceSource: &sliceSource{format: ggau.Format{SampleRate: 44100, Channels: 1}, samples: in},
		ahead:       20 * time.Millisecond,
	}
	conv, err := ggau.Convert(live, ggau.Format{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]float32, 960*2) // 20 ms at 48 kHz
	n, err := conv.ReadFrames(ctx, buf)
	if err != nil || n != 960 {
		t.Fatalf("ReadFrames = (%d, %v), want (960, nil)", n, err)
	}
	if live.maxAsk > 900 {
		t.Fatalf("Live source asked for %d frames in one read (want <= 900 for 20 ms)", live.maxAsk)
	}

	// Partial read with non-EOF error must still deliver converted samples before surfacing err.
	wantErr := errors.New("broken pipe")
	ps := &partialErrSource{
		format:  ggau.Format{SampleRate: 48000, Channels: 2},
		samples: makeSine(48000, 2, 128, 440),
		err:     wantErr,
	}
	pconv, err := ggau.Convert(ps, ggau.Format{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float32, 256)
	got, err := pconv.ReadFrames(ctx, out)
	if !errors.Is(err, wantErr) || got != 128 {
		t.Fatalf("partial err ReadFrames = (%d, %v), want (128, %v)", got, err, wantErr)
	}
}

func TestConvertUnalignedSeekAndFramesCeiling(t *testing.T) {
	ctx := context.Background()

	// 16 kHz -> 48 kHz (3x): 100 input frames = 300 output frames.
	// Unaligned seek to frame 101 (not a multiple of 3) must match sequential decode.
	in := makeSine(16000, 1, 2000, 440)
	src := &sliceSource{format: ggau.Format{SampleRate: 16000, Channels: 1}, samples: in, seekable: true}
	conv, err := ggau.Convert(src, ggau.Format{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	full := &captureSink{}
	total, err := ggau.Copy(ctx, full, conv)
	if err != nil || total != 6000 {
		t.Fatalf("full Copy = (%d, %v), want (6000, nil)", total, err)
	}

	sk := conv.(ggau.Seeker)
	const target = 1001
	if err := sk.SeekFrame(ctx, target); err != nil {
		t.Fatalf("SeekFrame(%d): %v", target, err)
	}
	tail := &captureSink{}
	n, err := ggau.Copy(ctx, tail, conv)
	if err != nil || n != total-target {
		t.Fatalf("tail Copy = (%d, %v), want (%d, nil)", n, err, total-target)
	}
	if snr := signalSNRDB(full.samples[target:], tail.samples, 0); snr < 80 {
		t.Fatalf("unaligned seek SNR = %.1f dB, want >= 80 dB", snr)
	}

	// Frames() must use ceiling matching Resampler.Drain (e.g., 1 frame at 48k -> 16k emits 1 frame).
	tiny := &sliceSource{format: ggau.Format{SampleRate: 48000, Channels: 1}, samples: []float32{0.5}}
	tinyConv, err := ggau.Convert(tiny, ggau.Format{SampleRate: 16000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	sz := tinyConv.(ggau.Sized)
	est, known := sz.Frames()
	tinySink := &captureSink{}
	actual, err := ggau.Copy(ctx, tinySink, tinyConv)
	if err != nil {
		t.Fatal(err)
	}
	if !known || est != actual {
		t.Fatalf("Frames() = (%d, %v), actual = %d", est, known, actual)
	}
}

func TestConvertSinkEdgeCases(t *testing.T) {
	// 1. Epoch-only change (Gap == 0) must drain old epoch and never mix epochs.
	// 2. Non-zero initial Frame and wall-clock Time propagation across chunks & drain.
	// 3. Repeated small gaps must NOT accumulate timeline drift.
	// 4. Extreme finite float (>= 1e9) must be sanitized without mutating caller slice (including pass-through).
	t0 := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	dst := &captureSink{}
	cs, err := ggau.ConvertSink(dst, ggau.Format{SampleRate: 16000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	// Non-zero initial Frame=300 (100 at 16 kHz), Epoch=1, Time=t0.
	blk1 := makeSine(48000, 1, 300, 440)
	if err := cs.WriteBlock(ggau.Block{Samples: blk1, Frame: 300, Epoch: 1, Time: t0}); err != nil {
		t.Fatal(err)
	}
	// Epoch change to 2 with Gap == 0 at contiguous Frame=600 (200 at 16 kHz).
	blk2 := makeSine(48000, 1, 300, 880)
	t1 := t0.Add(time.Second)
	if err := cs.WriteBlock(ggau.Block{Samples: blk2, Frame: 600, Epoch: 2, Time: t1}); err != nil {
		t.Fatal(err)
	}
	// Repeated tiny 1-frame gaps at 48 kHz -> 16 kHz must stay aligned (no runaway drift).
	pos := int64(900)
	for range 30 {
		pos += 1 // 1-frame gap
		if err := cs.WriteBlock(ggau.Block{Samples: []float32{0.1, 0.2, 0.3}, Frame: pos, Gap: 1, Epoch: 2}); err != nil {
			t.Fatal(err)
		}
		pos += 3
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if len(dst.blocks) == 0 || dst.blocks[0].Frame != 100 {
		t.Fatalf("first block Frame = %v, want 100", dst.blocks)
	}
	if dst.blocks[0].Time != t0 {
		t.Fatalf("first block Time = %v, want %v", dst.blocks[0].Time, t0)
	}
	var ep1Frames int64
	var ep2First *ggau.Block
	for i := range dst.blocks {
		b := &dst.blocks[i]
		if b.Epoch == 1 {
			ep1Frames += int64(len(b.Samples))
		} else if b.Epoch == 2 && ep2First == nil {
			ep2First = b
		}
	}
	if ep1Frames != 100 {
		t.Fatalf("epoch 1 drained frames = %d, want 100", ep1Frames)
	}
	if ep2First == nil || ep2First.Frame != 200 || ep2First.Time != t1 {
		t.Fatalf("epoch 2 first block = %+v, want Frame=200 Time=%v", ep2First, t1)
	}
	// Final end frame must be close to pos/3 (= 340), not inflated by 30 extra gaps.
	last := dst.blocks[len(dst.blocks)-1]
	endFrame := last.Frame + int64(len(last.Samples))
	if want := pos / 3; endFrame < want-2 || endFrame > want+5 {
		t.Fatalf("endFrame = %d after 30 tiny gaps, want ~%d", endFrame, want)
	}

	// Pass-through sanitization of >= 1e9 without mutating caller's slice.
	passDst := &captureSink{}
	passSink, err := ggau.ConvertSink(passDst, ggau.Format{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := passSink.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	caller := []float32{2e9, -2e9, 0.25}
	if err := passSink.WriteBlock(ggau.Block{Samples: caller, Frame: 0}); err != nil {
		t.Fatal(err)
	}
	if caller[0] != 2e9 || caller[1] != -2e9 {
		t.Fatal("pass-through ConvertSink mutated caller's Samples")
	}
	if passDst.samples[0] != 0 || passDst.samples[1] != 0 || passDst.samples[2] != 0.25 {
		t.Fatalf("pass-through samples = %v, want [0 0 0.25]", passDst.samples)
	}
	_ = passSink.Close()

	// Start after Close returns ErrClosed; Start after failed dst.Start cannot start twice.
	if err := passSink.Start(ggau.Format{SampleRate: 48000, Channels: 1}); !errors.Is(err, ggau.ErrClosed) {
		t.Fatalf("Start after Close = %v, want ErrClosed", err)
	}
	failInner := &captureSink{startErr: errors.New("nope")}
	failSink, err := ggau.ConvertSink(failInner, ggau.Format{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := failSink.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err == nil {
		t.Fatal("expected Start error")
	}
	if err := failSink.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err == nil || failInner.started != 1 {
		t.Fatalf("second Start after failure: err=%v started=%d", err, failInner.started)
	}
	_ = failSink.Close()
}
