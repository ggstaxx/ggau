package aac

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

type memWriteSeeker struct {
	buf []byte
	pos int64
}

func (m *memWriteSeeker) Write(p []byte) (int, error) {
	end := int(m.pos) + len(p)
	if end > len(m.buf) {
		m.buf = append(m.buf, make([]byte, end-len(m.buf))...)
	}
	copy(m.buf[m.pos:], p)
	m.pos += int64(len(p))
	return len(p), nil
}

func (m *memWriteSeeker) Seek(off int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = off
	case io.SeekCurrent:
		next = m.pos + off
	case io.SeekEnd:
		next = int64(len(m.buf)) + off
	default:
		return 0, errors.New("bad whence")
	}
	if next < 0 {
		return 0, errors.New("negative seek")
	}
	m.pos = next
	return next, nil
}

// fakeEncoder is a deterministic packetEncoder for cross-platform muxer tests.
type fakeEncoder struct {
	ch      int
	bps     int
	asc     []byte
	unit    []byte
	leading int64
	frames  int64
	rem     int64
	closed  bool
	seenPCM []float32
}

func newFakeEncoder(f ggau.Format, bps int, unit []byte, leading int64) *fakeEncoder {
	return &fakeEncoder{
		ch:      f.Channels,
		bps:     bps,
		asc:     makeAudioSpecificConfig(f.SampleRate, f.Channels),
		unit:    unit,
		leading: leading,
	}
}

func (e *fakeEncoder) config() []byte { return e.asc }
func (e *fakeEncoder) bitrate() int   { return e.bps }

func (e *fakeEncoder) encode(pcm []float32, emit func(unit []byte) error) error {
	e.seenPCM = append(e.seenPCM, pcm...)
	n := int64(len(pcm) / e.ch)
	e.frames += n
	e.rem += n
	for e.rem >= aacFrameSize {
		e.rem -= aacFrameSize
		if err := emit(e.unit); err != nil {
			return err
		}
	}
	return nil
}

func (e *fakeEncoder) flush(emit func(unit []byte) error) (int64, int64, error) {
	// Emit enough units to cover leading + frames.
	totalNeeded := (e.leading + e.frames + aacFrameSize - 1) / aacFrameSize
	if totalNeeded == 0 {
		totalNeeded = 1
	}
	emitted := (e.frames - e.rem) / aacFrameSize
	for emitted < totalNeeded {
		if err := emit(e.unit); err != nil {
			return 0, -1, err
		}
		emitted++
	}
	trailing := emitted*aacFrameSize - e.leading - e.frames
	return e.leading, trailing, nil
}

func (e *fakeEncoder) close() { e.closed = true }

// fakeSilentUnit returns a valid silent AAC-LC raw_data_block for 1 or 2 channels.
func fakeSilentUnit(ch int) []byte {
	if ch == 1 {
		// SCE: id(3)=0, tag(4)=0, gain(8)=100, ics_info(4)=0, section(7)=0, tools(3)=0, END(3)=7
		return []byte{0x00, 0xc8, 0x00, 0x07}
	}
	// CPE: id(3)=1, tag(4)=0, common_window(1)=0, 2x(gain(8)=100, ics(4)=0, sec(7)=0, tools(3)=0), END(3)=7
	return []byte{0x20, 0x64, 0x00, 0x01, 0x90, 0x00, 0x0e}
}

func withFakeEncoder(t *testing.T, fn func(f ggau.Format, bps int) (packetEncoder, error)) {
	t.Helper()
	prev := newEncoder
	newEncoder = fn
	t.Cleanup(func() { newEncoder = prev })
}

func TestWriterMuxerMockMP4AndADTS(t *testing.T) {
	for _, ch := range []int{1, 2} {
		format := ggau.Format{SampleRate: 48000, Channels: ch}
		unit := fakeSilentUnit(ch)
		var enc *fakeEncoder
		withFakeEncoder(t, func(f ggau.Format, bps int) (packetEncoder, error) {
			enc = newFakeEncoder(f, bps, unit, 2112)
			return enc, nil
		})

		// MP4 via seekable buffer with non-zero base offset.
		var ms memWriteSeeker
		_, _ = ms.Write([]byte("PREFIX1234"))
		w := NewWriter(&ms, Bitrate(96000))
		if err := w.Start(format); err != nil {
			t.Fatalf("ch=%d Start MP4: %v", ch, err)
		}
		// Include NaN, +Inf, partial trailing sample (when stereo), and a gap.
		src := make([]float32, 1500*ch+ch-1)
		src[0] = float32(math.NaN())
		if len(src) > 1 {
			src[1] = float32(math.Inf(1))
		}
		srcCopy := append([]float32(nil), src...)
		if err := w.WriteBlock(ggau.Block{Samples: src, Frame: 100, Gap: 100}); err != nil {
			t.Fatalf("ch=%d WriteBlock: %v", ch, err)
		}
		// Verify input slice was not mutated.
		if !math.IsNaN(float64(src[0])) || (len(src) > 1 && !math.IsInf(float64(src[1]), 1)) {
			t.Fatal("WriteBlock mutated caller's Block.Samples")
		}
		_ = srcCopy
		// Verify NaN/Inf were sanitized before reaching encoder.
		for i, v := range enc.seenPCM {
			if v-v != 0 {
				t.Fatalf("non-finite sample %v at %d reached encoder", v, i)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("ch=%d Close MP4: %v", ch, err)
		}
		if !enc.closed {
			t.Fatal("encoder was not closed")
		}
		if err := w.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}

		// Read back from base offset 10.
		r, err := NewReader(bytes.NewReader(ms.buf[10:]))
		if err != nil {
			t.Fatalf("ch=%d NewReader(MP4): %v", ch, err)
		}
		if r.Format() != format {
			t.Fatalf("format = %v, want %v", r.Format(), format)
		}
		if n, known := r.Frames(); !known || n != 1600 {
			t.Fatalf("Frames = (%d, %v), want (1600, true)", n, known)
		}

		// ADTS via plain non-seekable bytes.Buffer.
		var adtsBuf bytes.Buffer
		w2 := NewWriter(&adtsBuf, SkipGaps())
		if err := w2.Start(format); err != nil {
			t.Fatalf("ch=%d Start ADTS: %v", ch, err)
		}
		if err := w2.WriteBlock(ggau.Block{Samples: make([]float32, 2048*ch), Frame: 500, Gap: 500}); err != nil {
			t.Fatalf("ch=%d WriteBlock ADTS: %v", ch, err)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("ch=%d Close ADTS: %v", ch, err)
		}
		r2, err := NewReader(bytes.NewReader(adtsBuf.Bytes()))
		if err != nil {
			t.Fatalf("ch=%d NewReader(ADTS): %v", ch, err)
		}
		if r2.Format() != format {
			t.Fatalf("ADTS format = %v, want %v", r2.Format(), format)
		}
	}
}

func TestWriterValidationAndLifecycle(t *testing.T) {
	var enc *fakeEncoder
	withFakeEncoder(t, func(f ggau.Format, bps int) (packetEncoder, error) {
		enc = newFakeEncoder(f, bps, fakeSilentUnit(f.Channels), 0)
		return enc, nil
	})

	// Nil writer
	w := NewWriter(nil)
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil writer: got %v, want ErrInvalid", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close after failed Start: %v", err)
	}

	// MP4 on non-seekable writer
	var buf bytes.Buffer
	w = NewWriter(&buf, As(MP4))
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("MP4 on stream: got %v, want ErrUnsupported", err)
	}

	// Invalid container / negative bitrate / invalid format
	w = NewWriter(&buf, As(Container(99)))
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("bad container: got %v", err)
	}
	w = NewWriter(&buf, Bitrate(-1))
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err == nil {
		t.Fatal("negative bitrate succeeded")
	}
	w = NewWriter(&buf)
	if err := w.Start(ggau.Format{SampleRate: 0, Channels: 1}); !errors.Is(err, ggau.ErrFormat) {
		t.Fatalf("bad format: got %v, want ErrFormat", err)
	}

	// WriteBlock before Start, Start twice, WriteBlock after Close
	var ms memWriteSeeker
	w = NewWriter(&ms)
	if err := w.WriteBlock(ggau.Block{Samples: []float32{0}}); !errors.Is(err, ggau.ErrClosed) {
		t.Fatalf("WriteBlock before Start: got %v", err)
	}
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err == nil {
		t.Fatal("second Start succeeded")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteBlock(ggau.Block{Samples: []float32{0}}); !errors.Is(err, ggau.ErrClosed) {
		t.Fatalf("WriteBlock after Close: got %v", err)
	}

	// Close without Start must be safe no-op
	w = NewWriter(&ms)
	if err := w.Close(); err != nil {
		t.Fatalf("Close without Start: %v", err)
	}
}

func TestWriterStickyErrorClosesEncoder(t *testing.T) {
	var enc *fakeEncoder
	withFakeEncoder(t, func(f ggau.Format, bps int) (packetEncoder, error) {
		enc = newFakeEncoder(f, bps, fakeSilentUnit(f.Channels), 0)
		return enc, nil
	})
	wantErr := errors.New("disk full")
	fw := &failWriter{failAfter: 1, err: wantErr} // allow ftyp? Use ADTS so Start writes nothing
	w := NewWriter(fw, As(ADTS))
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	err := w.WriteBlock(ggau.Block{Samples: make([]float32, 2048)})
	if !errors.Is(err, wantErr) {
		t.Fatalf("WriteBlock err = %v, want %v", err, wantErr)
	}
	// Sticky error on subsequent WriteBlock
	if err2 := w.WriteBlock(ggau.Block{Samples: make([]float32, 1024)}); !errors.Is(err2, wantErr) {
		t.Fatalf("second WriteBlock err = %v, want %v", err2, wantErr)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close after write error: %v", err)
	}
	if !enc.closed {
		t.Fatal("native encoder leaked after write error")
	}

	// Encoder failure mid-recording still finalizes MP4 so already-written units remain readable.
	encErr := errors.New("encoder boom")
	var enc2 *failingFakeEncoder
	withFakeEncoder(t, func(f ggau.Format, bps int) (packetEncoder, error) {
		enc2 = &failingFakeEncoder{fakeEncoder: newFakeEncoder(f, bps, fakeSilentUnit(f.Channels), 0), failAfterUnits: 2, err: encErr}
		return enc2, nil
	})
	var ms memWriteSeeker
	w2 := NewWriter(&ms)
	if err := w2.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := w2.WriteBlock(ggau.Block{Samples: make([]float32, 3072)}); !errors.Is(err, encErr) {
		t.Fatalf("WriteBlock err = %v, want %v", err, encErr)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close after encoder error: %v", err)
	}
	if !enc2.closed {
		t.Fatal("encoder2 not closed")
	}
	r2, err := NewReader(bytes.NewReader(ms.buf))
	if err != nil {
		t.Fatalf("recovered MP4 unreadable: %v", err)
	}
	if n, known := r2.Frames(); !known || n == 0 {
		t.Fatalf("recovered MP4 Frames = (%d, %v), want >0", n, known)
	}
}

type failingFakeEncoder struct {
	*fakeEncoder
	emitted        int
	failAfterUnits int
	err            error
}

func (e *failingFakeEncoder) encode(pcm []float32, emit func(unit []byte) error) error {
	return e.fakeEncoder.encode(pcm, func(u []byte) error {
		if e.emitted >= e.failAfterUnits {
			return e.err
		}
		e.emitted++
		return emit(u)
	})
}

type failWriter struct {
	writes    int
	failAfter int
	err       error
}

func (f *failWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.writes >= f.failAfter {
		return 0, f.err
	}
	return len(p), nil
}

// sparseWriteSeeker keeps only the first bytes and the final moov write so
// >4 GiB MP4 tests do not allocate gigabytes of memory.
type sparseWriteSeeker struct {
	head [128]byte
	tail []byte
	pos  int64
}

func (s *sparseWriteSeeker) Write(p []byte) (int, error) {
	if s.pos < int64(len(s.head)) {
		copy(s.head[s.pos:], p)
	} else {
		s.tail = append(s.tail[:0], p...)
	}
	s.pos += int64(len(p))
	return len(p), nil
}

func (s *sparseWriteSeeker) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		s.pos = off
	case io.SeekCurrent:
		s.pos += off
	default:
		return 0, errors.New("unsupported whence")
	}
	return s.pos, nil
}

// TestMP4Muxer64Bit verifies mdat 64-bit extension and co64 chunk offsets
// without allocating 4 GiB of memory.
func TestMP4Muxer64Bit(t *testing.T) {
	var sw sparseWriteSeeker
	m := newMP4Muxer(&sw, 0)
	if err := m.start(ggau.Format{SampleRate: 48000, Channels: 2}, makeAudioSpecificConfig(48000, 2), 128000); err != nil {
		t.Fatal(err)
	}
	// Simulate >4 GiB written payload.
	m.written = math.MaxUint32 + 100
	m.sizes = []uint32{10, 20}
	m.chunks = []int64{mp4DataOff, math.MaxUint32 + 50}
	if err := m.finish(0, 0, 2048); err != nil {
		t.Fatalf("finish 64-bit: %v", err)
	}
	// Check 64-bit mdat header at offset 28: size=1, type="mdat", largesize=16+written.
	hdr := sw.head[mp4FtypSize : mp4FtypSize+16]
	if got := binary.BigEndian.Uint32(hdr[0:4]); got != 1 {
		t.Fatalf("mdat size field = %d, want 1", got)
	}
	if string(hdr[4:8]) != "mdat" {
		t.Fatalf("mdat type = %q, want mdat", hdr[4:8])
	}
	if got := binary.BigEndian.Uint64(hdr[8:16]); got != uint64(16+m.written) {
		t.Fatalf("mdat largesize = %d, want %d", got, 16+m.written)
	}
	// Check that written moov contains co64 instead of stco.
	if !bytes.Contains(sw.tail, []byte("co64")) {
		t.Fatal("expected co64 box for >4 GiB chunk offsets")
	}
	if bytes.Contains(sw.tail, []byte("stco")) {
		t.Fatal("unexpected stco box when co64 is needed")
	}
}

func sinePCM(rate, ch, frames int, freq float64) []float32 {
	out := make([]float32, frames*ch)
	for i := range frames {
		v := float32(0.5 * math.Sin(2*math.Pi*freq*float64(i)/float64(rate)))
		for c := range ch {
			if c == 1 {
				out[i*ch+c] = float32(0.5 * math.Sin(2*math.Pi*(freq*1.5)*float64(i)/float64(rate)))
			} else {
				out[i*ch+c] = v
			}
		}
	}
	return out
}

func decodeAll(t interface {
	Helper()
	Fatalf(string, ...any)
}, r *Reader) []float32 {
	t.Helper()
	ch := r.Format().Channels
	var out []float32
	buf := make([]float32, 4096*ch)
	for {
		n, err := r.ReadFrames(context.Background(), buf)
		out = append(out, buf[:n*ch]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("ReadFrames: %v", err)
		}
	}
}

// signalSNR computes SNR in dB between reference and decoded (allowing small
// edge transients at start/end of lossy AAC streams).
func signalSNR(ref, got []float32, trim int) float64 {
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

func skipIfNoPlatformEncoder(t testing.TB) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skipf("no platform AAC encoder on %s", runtime.GOOS)
	}
}

func TestPlatformAACEncodeRoundTrip(t *testing.T) {
	skipIfNoPlatformEncoder(t)

	cases := []struct {
		name    string
		rate    int
		ch      int
		bitrate int
		frames  int
	}{
		{"48k_stereo_128k", 48000, 2, 128000, 48000},
		{"48k_mono_64k", 48000, 1, 64000, 48000},
		{"44k1_stereo_192k", 44100, 2, 192000, 44100},
		{"44k1_mono_default", 44100, 1, 0, 22050},
		{"short_1frame", 48000, 2, 128000, 1},
		{"short_1024", 48000, 1, 64000, 1024},
		{"non_multiple_3777", 48000, 2, 128000, 3777},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ggau.Format{SampleRate: tc.rate, Channels: tc.ch}
			in := sinePCM(tc.rate, tc.ch, tc.frames, 440)

			var ms memWriteSeeker
			var opts []Option
			if tc.bitrate > 0 {
				opts = append(opts, Bitrate(tc.bitrate))
			}
			w := NewWriter(&ms, opts...)
			if err := w.Start(f); err != nil {
				if errors.Is(err, ErrUnsupported) {
					t.Skipf("encoder unsupported: %v", err)
				}
				t.Fatalf("Start: %v", err)
			}
			// Feed in irregular chunks.
			chunkSizes := []int{17, 333, 1500, 4096, 513}
			off := 0
			for ci := 0; off < tc.frames; ci++ {
				n := min(chunkSizes[ci%len(chunkSizes)], tc.frames-off)
				if err := w.WriteBlock(ggau.Block{
					Samples: in[off*tc.ch : (off+n)*tc.ch],
					Frame:   int64(off),
				}); err != nil {
					t.Fatalf("WriteBlock: %v", err)
				}
				off += n
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			r, err := NewReader(bytes.NewReader(ms.buf))
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if r.Format() != f {
				t.Fatalf("Format = %v, want %v", r.Format(), f)
			}
			gotFrames, known := r.Frames()
			if !known || gotFrames != int64(tc.frames) {
				t.Fatalf("Frames = (%d, %v), want (%d, true)", gotFrames, known, tc.frames)
			}
			got := decodeAll(t, r)
			if len(got) != tc.frames*tc.ch {
				t.Fatalf("decoded %d samples, want %d", len(got), tc.frames*tc.ch)
			}
			// For signals long enough to stabilize, verify high-fidelity SNR.
			if tc.frames >= 16000 {
				snr := signalSNR(in, got, 2048*tc.ch)
				if snr < 25 {
					t.Fatalf("SNR = %.1f dB, want >= 25 dB", snr)
				}
			}

			// Verify seeking mid-file matches sequential decode.
			if tc.frames >= 16000 {
				target := int64(tc.frames / 2)
				if err := r.SeekFrame(context.Background(), target); err != nil {
					t.Fatalf("SeekFrame(%d): %v", target, err)
				}
				tail := decodeAll(t, r)
				wantTail := got[int(target)*tc.ch:]
				if len(tail) != len(wantTail) {
					t.Fatalf("after seek len=%d, want %d", len(tail), len(wantTail))
				}
				if seekSNR := signalSNR(wantTail, tail, 0); seekSNR < 60 {
					t.Fatalf("seek vs sequential SNR = %.1f dB, want >= 60 dB", seekSNR)
				}
			}
		})
	}
}

func TestPlatformAACEncodeADTSAndZeroFrames(t *testing.T) {
	skipIfNoPlatformEncoder(t)

	f := ggau.Format{SampleRate: 48000, Channels: 2}
	in := sinePCM(48000, 2, 24000, 440)

	// ADTS streaming to bytes.Buffer (Auto selects ADTS).
	var buf bytes.Buffer
	w := NewWriter(&buf, Bitrate(128000))
	if err := w.Start(f); err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skipf("encoder unsupported: %v", err)
		}
		t.Fatalf("Start ADTS: %v", err)
	}
	if err := w.WriteBlock(ggau.Block{Samples: in}); err != nil {
		t.Fatalf("WriteBlock ADTS: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close ADTS: %v", err)
	}
	r, err := NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewReader(ADTS): %v", err)
	}
	if r.Format() != f {
		t.Fatalf("ADTS Format = %v, want %v", r.Format(), f)
	}
	got := decodeAll(t, r)
	if len(got) < len(in) {
		t.Fatalf("ADTS decoded %d samples < input %d", len(got), len(in))
	}

	// Zero-frame MP4 recording: Start immediately followed by Close.
	var empty memWriteSeeker
	w0 := NewWriter(&empty)
	if err := w0.Start(f); err != nil {
		t.Fatalf("Start empty: %v", err)
	}
	if err := w0.Close(); err != nil {
		t.Fatalf("Close empty: %v", err)
	}
	if len(empty.buf) == 0 {
		t.Fatal("empty recording wrote 0 bytes")
	}
	r0, err := NewReader(bytes.NewReader(empty.buf))
	if err != nil {
		t.Fatalf("NewReader(empty m4a): %v", err)
	}
	if n, known := r0.Frames(); !known || n != 0 {
		t.Fatalf("empty m4a Frames = (%d, %v), want (0, true)", n, known)
	}
	if got0 := decodeAll(t, r0); len(got0) != 0 {
		t.Fatalf("empty m4a decoded %d samples, want 0", len(got0))
	}
}

func TestPlatformAACEncodeGaps(t *testing.T) {
	skipIfNoPlatformEncoder(t)

	f := ggau.Format{SampleRate: 48000, Channels: 1}
	tone := sinePCM(48000, 1, 8000, 440)
	for _, skip := range []bool{false, true} {
		var ms memWriteSeeker
		var opts []Option
		if skip {
			opts = append(opts, SkipGaps())
		}
		w := NewWriter(&ms, opts...)
		if err := w.Start(f); err != nil {
			if errors.Is(err, ErrUnsupported) {
				t.Skipf("encoder unsupported: %v", err)
			}
			t.Fatal(err)
		}
		if err := w.WriteBlock(ggau.Block{Samples: tone, Frame: 0}); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteBlock(ggau.Block{Samples: tone, Frame: 12000, Gap: 4000}); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := NewReader(bytes.NewReader(ms.buf))
		if err != nil {
			t.Fatal(err)
		}
		want := int64(20000)
		if skip {
			want = 16000
		}
		if got, known := r.Frames(); !known || got != want {
			t.Fatalf("skip=%v: Frames = (%d, %v), want (%d, true)", skip, got, known, want)
		}
	}
}

func TestPlatformAACEncodeConcurrent(t *testing.T) {
	skipIfNoPlatformEncoder(t)

	f := ggau.Format{SampleRate: 48000, Channels: 2}
	in := sinePCM(48000, 2, 16000, 440)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ms memWriteSeeker
			w := NewWriter(&ms)
			if err := w.Start(f); err != nil {
				errs <- err
				return
			}
			if err := w.WriteBlock(ggau.Block{Samples: in}); err != nil {
				_ = w.Close()
				errs <- err
				return
			}
			if err := w.Close(); err != nil {
				errs <- err
				return
			}
			r, err := NewReader(bytes.NewReader(ms.buf))
			if err != nil {
				errs <- err
				return
			}
			if n, _ := r.Frames(); n != 16000 {
				errs <- errors.New("wrong frame count")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if errors.Is(err, ErrUnsupported) {
			t.Skipf("encoder unsupported: %v", err)
		}
		t.Fatal(err)
	}
}

func TestPlatformAACRecordWithEngine(t *testing.T) {
	skipIfNoPlatformEncoder(t)

	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()

	var ms memWriteSeeker
	sink := NewWriter(&ms, Bitrate(128000))
	rec, err := eng.Record(context.Background(), sink, ggau.RecordConfig{
		Format: ggau.Format{SampleRate: 48000, Channels: 1},
	})
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skipf("encoder unsupported: %v", err)
		}
		t.Fatalf("Record: %v", err)
	}
	in := sinePCM(48000, 1, 24000, 440)
	w.Microphone("").Feed(in)
	w.Advance(500 * 1e6) // 500ms
	stats, err := rec.Stop()
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stats.Frames == 0 {
		t.Fatal("recorded 0 frames")
	}

	r, err := NewReader(bytes.NewReader(ms.buf))
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if n, known := r.Frames(); !known || n != stats.Frames {
		t.Fatalf("Frames = (%d, %v), want (%d, true)", n, known, stats.Frames)
	}
}

func TestDarwinAFInfoValidatesM4A(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin only")
	}
	afinfo, err := exec.LookPath("afinfo")
	if err != nil {
		t.Skip("afinfo not installed")
	}
	path := filepath.Join(t.TempDir(), "test.m4a")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(f, Bitrate(128000))
	format := ggau.Format{SampleRate: 48000, Channels: 2}
	if err := w.Start(format); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := w.WriteBlock(ggau.Block{Samples: sinePCM(48000, 2, 48000, 440)}); err != nil {
		_ = w.Close()
		_ = f.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(afinfo, path).CombinedOutput()
	if err != nil {
		t.Fatalf("afinfo failed: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("aac ")) || !bytes.Contains(out, []byte("48000 valid frames")) {
		t.Fatalf("unexpected afinfo output:\n%s", out)
	}
}

func TestFFmpegValidatesAACOutput(t *testing.T) {
	skipIfNoPlatformEncoder(t)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	const frames = 48000
	format := ggau.Format{SampleRate: 48000, Channels: 2}
	in := sinePCM(48000, 2, frames, 440)

	for _, tc := range []struct {
		name string
		ext  string
		cont Container
	}{
		{"m4a", ".m4a", MP4},
		{"adts", ".aac", ADTS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out"+tc.ext)
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			w := NewWriter(f, As(tc.cont), Bitrate(128000))
			if err := w.Start(format); err != nil {
				_ = f.Close()
				if errors.Is(err, ErrUnsupported) {
					t.Skipf("encoder unsupported: %v", err)
				}
				t.Fatal(err)
			}
			if err := w.WriteBlock(ggau.Block{Samples: in}); err != nil {
				_ = w.Close()
				_ = f.Close()
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			cmd := exec.Command(ffmpeg, "-v", "error", "-i", path, "-f", "f32le", "-")
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("ffmpeg failed: %v\nstderr: %s", err, stderr.String())
			}
			if stderr.Len() > 0 {
				t.Fatalf("ffmpeg reported errors: %s", stderr.String())
			}
			raw := stdout.Bytes()
			got := make([]float32, len(raw)/4)
			for i := range got {
				got[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
			}
			if tc.cont == MP4 {
				if len(got) != frames*2 {
					t.Fatalf("ffmpeg decoded %d samples from m4a, want %d", len(got), frames*2)
				}
				if snr := signalSNR(in, got, 2048*2); snr < 25 {
					t.Fatalf("ffmpeg m4a SNR = %.1f dB, want >= 25 dB", snr)
				}
			} else if len(got) < frames*2 {
				t.Fatalf("ffmpeg decoded %d samples from adts < %d", len(got), frames*2)
			}
		})
	}
}

func TestHomunAACWriterRoundTrip(t *testing.T) {
	skipIfNoPlatformEncoder(t)

	homun.Check(t, func(t *homun.T) {
		ch := t.Draw("ch", gen.IntRange(1, 2))
		rate := t.Draw("rate", gen.OneOf(44100, 48000))
		skipGaps := t.Draw("skipGaps", gen.Bool())
		seekable := t.Draw("seekable", gen.Bool())
		nBlocks := t.Draw("nBlocks", gen.IntRange(1, 6))

		var opts []Option
		if skipGaps {
			opts = append(opts, SkipGaps())
		}

		format := ggau.Format{SampleRate: rate, Channels: ch}
		var outBuf bytes.Buffer
		var target io.Writer = &outBuf
		var ms *memWriteSeeker
		if seekable {
			ms = &memWriteSeeker{}
			target = ms
		}

		w := NewWriter(target, opts...)
		if err := w.Start(format); err != nil {
			if errors.Is(err, ErrUnsupported) {
				t.Skip("encoder unsupported")
			}
			t.Fatalf("Start: %v", err)
		}

		var totalFrames int64
		for b := range nBlocks {
			var gap int64
			if t.Draw("hasGap", gen.BoolP(0.25)) {
				gap = int64(t.Draw("gap", gen.IntRange(0, 500)))
			}
			nFrames := t.Draw("nFrames", gen.IntRangeEdges(1, 2000, 1, 17, 1024))
			samples := make([]float32, nFrames*ch)
			for i := range samples {
				samples[i] = float32(0.4 * math.Sin(float64(b*2000+i)*0.08))
			}
			if err := w.WriteBlock(ggau.Block{Samples: samples, Frame: totalFrames + gap, Gap: gap}); err != nil {
				t.Fatalf("WriteBlock: %v", err)
			}
			if !skipGaps {
				totalFrames += gap
			}
			totalFrames += int64(nFrames)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		t.Always("close_idempotent", w.Close() == nil)

		var raw []byte
		if seekable {
			raw = ms.buf
		} else {
			raw = outBuf.Bytes()
		}
		r, err := NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("NewReader: %v", err)
		}
		t.Always("format_match", r.Format() == format)
		if seekable {
			gotFrames, known := r.Frames()
			t.Always("mp4_exact_frames", known && gotFrames == totalFrames)
		}
		got := decodeAll(t, r)
		if seekable {
			t.Always("mp4_decoded_len", int64(len(got)) == totalFrames*int64(ch))
		} else {
			t.Always("adts_decoded_min", int64(len(got)) >= totalFrames*int64(ch))
		}
	}, homun.WithChecks(30))
}
