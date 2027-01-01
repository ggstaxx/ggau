package opus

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
	"testing"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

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

func decodeAllOpus(t interface {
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

func snrDB(ref, got []float32, trim int) float64 {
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

func TestOpusWriterRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		rate    int
		ch      int
		bitrate int
		frames  int
	}{
		{"48k_stereo_128k", 48000, 2, 128000, 48000},
		{"48k_mono_64k", 48000, 1, 64000, 48000},
		{"48k_exact_page_boundary", 48000, 2, 96000, pagePacketsTarget * encFrameSize},
		{"48k_exact_page_minus_preskip", 48000, 2, 96000, pagePacketsTarget*encFrameSize - encPreSkip},
		{"48k_short_1frame", 48000, 1, 0, 1},
		{"48k_zero_frames", 48000, 2, 0, 0},
		{"48k_non_multiple", 48000, 2, 128000, 3777},
		{"44k1_stereo_resampled", 44100, 2, 128000, 22050},
		{"16k_mono_resampled", 16000, 1, 32000, 8000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := ggau.Format{SampleRate: tc.rate, Channels: tc.ch}
			in := sinePCM(tc.rate, tc.ch, tc.frames, 440)

			var buf bytes.Buffer
			var opts []Option
			if tc.bitrate > 0 {
				opts = append(opts, Bitrate(tc.bitrate))
			}
			w := NewWriter(&buf, opts...)
			if err := w.Start(f); err != nil {
				t.Fatalf("Start: %v", err)
			}
			chunkSizes := []int{17, 333, 1500, 960, 4096}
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
			if err := w.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}

			r, err := NewReader(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			wantFmt := ggau.Format{SampleRate: 48000, Channels: tc.ch}
			if r.Format() != wantFmt {
				t.Fatalf("Format = %v, want %v", r.Format(), wantFmt)
			}
			gotFrames, known := r.Frames()
			if !known {
				t.Fatal("Frames unknown on seekable Ogg Opus")
			}
			if tc.rate == 48000 {
				if gotFrames != int64(tc.frames) {
					t.Fatalf("Frames = %d, want %d", gotFrames, tc.frames)
				}
			} else {
				want48k := int64(tc.frames) * 48000 / int64(tc.rate)
				if diff := gotFrames - want48k; diff < -2 || diff > 2 {
					t.Fatalf("resampled Frames = %d, want ~%d", gotFrames, want48k)
				}
			}
			got := decodeAllOpus(t, r)
			if int64(len(got)) != gotFrames*int64(tc.ch) {
				t.Fatalf("decoded %d samples, want %d", len(got), gotFrames*int64(tc.ch))
			}
			if tc.rate == 48000 && tc.frames >= 16000 {
				snr := snrDB(in, got, 960*tc.ch)
				if snr < 25 {
					t.Fatalf("SNR = %.1f dB, want >= 25 dB", snr)
				}
				// Verify seeking mid-file matches sequential decode.
				target := int64(tc.frames / 2)
				if err := r.SeekFrame(context.Background(), target); err != nil {
					t.Fatalf("SeekFrame(%d): %v", target, err)
				}
				tail := decodeAllOpus(t, r)
				wantTail := got[int(target)*tc.ch:]
				if len(tail) != len(wantTail) {
					t.Fatalf("after seek len=%d, want %d", len(tail), len(wantTail))
				}
				if seekSNR := snrDB(wantTail, tail, 0); seekSNR < 60 {
					t.Fatalf("seek vs sequential SNR = %.1f dB, want >= 60 dB", seekSNR)
				}
			}
		})
	}
}

func TestOpusWriterGapsAndSanitize(t *testing.T) {
	f := ggau.Format{SampleRate: 48000, Channels: 2}
	for _, skip := range []bool{false, true} {
		var buf bytes.Buffer
		var opts []Option
		if skip {
			opts = append(opts, SkipGaps())
		}
		w := NewWriter(&buf, opts...)
		if err := w.Start(f); err != nil {
			t.Fatal(err)
		}
		src := sinePCM(48000, 2, 4800, 440)
		src[0] = float32(math.NaN())
		src[1] = float32(math.Inf(-1))
		if err := w.WriteBlock(ggau.Block{Samples: src, Frame: 0}); err != nil {
			t.Fatal(err)
		}
		if !math.IsNaN(float64(src[0])) || !math.IsInf(float64(src[1]), -1) {
			t.Fatal("WriteBlock mutated caller's Block.Samples")
		}
		if err := w.WriteBlock(ggau.Block{Samples: sinePCM(48000, 2, 4800, 440), Frame: 9600, Gap: 4800}); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := NewReader(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		want := int64(14400)
		if skip {
			want = 9600
		}
		if got, known := r.Frames(); !known || got != want {
			t.Fatalf("skip=%v: Frames = (%d, %v), want (%d, true)", skip, got, known, want)
		}
	}
}

func TestOpusWriterValidationAndLifecycle(t *testing.T) {
	w := NewWriter(nil)
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil writer: got %v, want ErrInvalid", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close after failed Start: %v", err)
	}

	var buf bytes.Buffer
	w = NewWriter(&buf, Bitrate(100))
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 1}); err == nil {
		t.Fatal("too-low bitrate succeeded")
	}
	w = NewWriter(&buf)
	if err := w.Start(ggau.Format{SampleRate: 0, Channels: 1}); !errors.Is(err, ggau.ErrFormat) {
		t.Fatalf("bad format: got %v, want ErrFormat", err)
	}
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
}

func TestOpusWriterRecordWithEngine(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()

	var buf bytes.Buffer
	rec, err := eng.Record(context.Background(), NewWriter(&buf, Bitrate(64000)), ggau.RecordConfig{
		Format: ggau.Format{SampleRate: 48000, Channels: 1},
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	w.Microphone("").Feed(sinePCM(48000, 1, 24000, 440))
	w.Advance(500 * 1e6) // 500ms
	stats, err := rec.Stop()
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	r, err := NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	if n, known := r.Frames(); !known || n != stats.Frames {
		t.Fatalf("Frames = (%d, %v), want (%d, true)", n, known, stats.Frames)
	}
}

func TestHomunOpusWriterRoundTrip(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ch := t.Draw("ch", gen.IntRange(1, 2))
		skipGaps := t.Draw("skipGaps", gen.Bool())
		nBlocks := t.Draw("nBlocks", gen.IntRange(0, 6))

		var opts []Option
		if skipGaps {
			opts = append(opts, SkipGaps())
		}
		var buf bytes.Buffer
		w := NewWriter(&buf, opts...)
		if err := w.Start(ggau.Format{SampleRate: 48000, Channels: ch}); err != nil {
			t.Fatalf("Start: %v", err)
		}

		var totalFrames int64
		for b := range nBlocks {
			var gap int64
			if t.Draw("hasGap", gen.BoolP(0.25)) {
				gap = int64(t.Draw("gap", gen.IntRange(0, 500)))
			}
			nFrames := t.Draw("nFrames", gen.IntRangeEdges(0, 2000, 0, 1, 17, 960))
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

		r, err := NewReader(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("NewReader: %v", err)
		}
		gotFrames, known := r.Frames()
		t.Always("exact_frames", known && gotFrames == totalFrames)
		got := decodeAllOpus(t, r)
		t.Always("decoded_len", int64(len(got)) == totalFrames*int64(ch))
	}, homun.WithChecks(30))
}

func TestFFmpegValidatesOpusOutput(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	const frames = 48000
	in := sinePCM(48000, 2, frames, 440)
	path := filepath.Join(t.TempDir(), "out.opus")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(f, Bitrate(128000))
	if err := w.Start(ggau.Format{SampleRate: 48000, Channels: 2}); err != nil {
		_ = f.Close()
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
	if len(got) != frames*2 {
		t.Fatalf("ffmpeg decoded %d samples from opus, want %d", len(got), frames*2)
	}
	if snr := snrDB(in, got, 960*2); snr < 25 {
		t.Fatalf("ffmpeg opus SNR = %.1f dB, want >= 25 dB", snr)
	}
}
