package native

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/codec/aac"
	"github.com/ggstaxx/ggau/codec/flac"
	"github.com/ggstaxx/ggau/codec/wav"
	"github.com/ggstaxx/ggau/ggautest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

type fakeBackend struct {
	fmt     ggau.Format
	samples []float32
	pos     int64
	seekOK  bool
	known   bool
	readErr error
	closed  int
}

func (f *fakeBackend) format() ggau.Format { return f.fmt }
func (f *fakeBackend) frames() (int64, bool) {
	if !f.known {
		return 0, false
	}
	return int64(len(f.samples) / f.fmt.Channels), true
}
func (f *fakeBackend) canSeek() bool { return f.seekOK }
func (f *fakeBackend) read(ctx context.Context, dst []float32) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.readErr != nil {
		return 0, f.readErr
	}
	ch := f.fmt.Channels
	total := int64(len(f.samples) / ch)
	if f.pos >= total {
		return 0, io.EOF
	}
	want := min(int64(len(dst)/ch), total-f.pos)
	copy(dst[:int(want)*ch], f.samples[int(f.pos)*ch:int(f.pos+want)*ch])
	f.pos += want
	return int(want), nil
}
func (f *fakeBackend) seek(frame int64) error {
	f.pos = frame
	return nil
}
func (f *fakeBackend) close() error {
	f.closed++
	return nil
}

func withFakeBackends(t *testing.T, fb *fakeBackend) {
	t.Helper()
	prevFile, prevReader := openFileBackend, openReaderBackend
	openFileBackend = func(string, options) (decoderBackend, error) { return fb, nil }
	openReaderBackend = func(io.Reader, options) (decoderBackend, error) { return fb, nil }
	t.Cleanup(func() {
		openFileBackend, openReaderBackend = prevFile, prevReader
	})
}

func TestReaderMockLifecycleAndSanitize(t *testing.T) {
	fb := &fakeBackend{
		fmt:     ggau.Format{SampleRate: 48000, Channels: 2},
		samples: []float32{float32(math.NaN()), float32(math.Inf(1)), 0.5, -0.5, 0.25, -0.25},
		seekOK:  true,
		known:   true,
	}
	withFakeBackends(t, fb)

	// Invalid arguments.
	if _, err := Open(""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Open empty: got %v, want ErrInvalid", err)
	}
	if _, err := NewReader(nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("NewReader nil: got %v, want ErrInvalid", err)
	}

	r, err := Open("dummy.m4a", Hint(".M4A"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if r.Format() != fb.fmt {
		t.Fatalf("Format = %v, want %v", r.Format(), fb.fmt)
	}
	if n, known := r.Frames(); !known || n != 3 {
		t.Fatalf("Frames = (%d, %v), want (3, true)", n, known)
	}
	if !r.CanSeek() {
		t.Fatal("CanSeek = false")
	}

	ctx := context.Background()
	buf := make([]float32, 6)
	n, err := r.ReadFrames(ctx, buf)
	if err != nil || n != 3 {
		t.Fatalf("ReadFrames = (%d, %v), want (3, nil)", n, err)
	}
	if buf[0] != 0 || buf[1] != 0 || buf[2] != 0.5 || buf[3] != -0.5 {
		t.Fatalf("sanitized buf = %v", buf)
	}
	if _, err := r.ReadFrames(ctx, buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}

	// Negative seek and seek past end.
	if err := r.SeekFrame(ctx, -1); err == nil {
		t.Fatal("negative seek succeeded")
	}
	if err := r.SeekFrame(ctx, 100); err != nil {
		t.Fatalf("seek past end: %v", err)
	}
	if _, err := r.ReadFrames(ctx, buf); !errors.Is(err, io.EOF) {
		t.Fatalf("read after seek past end: got %v", err)
	}

	// Seek back to frame 1.
	if err := r.SeekFrame(ctx, 1); err != nil {
		t.Fatalf("SeekFrame(1): %v", err)
	}
	n, err = r.ReadFrames(ctx, buf[:4])
	if err != nil || n != 2 || buf[0] != 0.5 || buf[2] != 0.25 {
		t.Fatalf("after seek: n=%d err=%v buf=%v", n, err, buf[:4])
	}

	// Canceled context.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.ReadFrames(cctx, buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ReadFrames: got %v", err)
	}
	if err := r.SeekFrame(cctx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SeekFrame: got %v", err)
	}

	// Idempotent Close and post-Close errors.
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if fb.closed != 1 {
		t.Fatalf("backend closed %d times, want 1", fb.closed)
	}
	if _, err := r.ReadFrames(ctx, buf); !errors.Is(err, ggau.ErrClosed) {
		t.Fatalf("ReadFrames after Close: got %v", err)
	}
	if err := r.SeekFrame(ctx, 0); !errors.Is(err, ggau.ErrClosed) {
		t.Fatalf("SeekFrame after Close: got %v", err)
	}

	// Unknown length + seek past end must not fabricate a bogus Frames() value.
	fb2 := &fakeBackend{
		fmt:     ggau.Format{SampleRate: 48000, Channels: 1},
		samples: []float32{0.1, 0.2, 0.3},
		seekOK:  true,
		known:   false,
	}
	withFakeBackends(t, fb2)
	r2, err := Open("unknown.raw")
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if err := r2.SeekFrame(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := r2.ReadFrames(ctx, buf[:1]); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
	if n, known := r2.Frames(); known {
		t.Fatalf("Frames became (%d, true) after seek-past-EOF on unknown stream", n)
	}
}

func TestSniffHintAndDownmix(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{".M4A", "m4a"},
		{"mp3", "mp3"},
		{"song.flac", "flac"},
		{"  .AIFF ", "aiff"},
		{"", ""},
	} {
		if got := normalizeHint(tc.in); got != tc.want {
			t.Errorf("normalizeHint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		head []byte
		want string
	}{
		{[]byte("RIFF\x00\x00\x00\x00WAVE"), "wav"},
		{[]byte("RF64\x00\x00\x00\x00WAVE"), "wav"},
		{[]byte("FORM\x00\x00\x00\x00AIFF"), "aiff"},
		{[]byte("caff\x00\x01\x00\x00"), "caf"},
		{[]byte("fLaC\x00\x00\x00\x22"), "flac"},
		{[]byte("OggS\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01\x13OpusHead"), "opus"},
		{[]byte("OggS\x00\x02\x00\x00\x00\x00"), "ogg"},
		{[]byte("\x00\x00\x00\x18ftypM4A "), "m4a"},
		{[]byte("ID3\x03\x00"), "mp3"},
		{[]byte{0xff, 0xf1, 0x50, 0x80}, "aac"},
		{[]byte{0xff, 0xfb, 0x90, 0x00}, "mp3"},
		{[]byte{0x0b, 0x77, 0x00, 0x00}, "ac3"},
		{[]byte("unknown"), ""},
	} {
		if got := sniffExt(tc.head); got != tc.want {
			t.Errorf("sniffExt(%x) = %q, want %q", tc.head, got, tc.want)
		}
	}

	for ch := 3; ch <= 8; ch++ {
		mat := downmixMatrix(ch)
		if len(mat) != ch {
			t.Fatalf("downmixMatrix(%d) len = %d", ch, len(mat))
		}
		src := make([]float32, 4*ch)
		for i := range src {
			src[i] = 0.25
		}
		dst := make([]float32, 4*2)
		mixToStereo(dst, src, ch, mat)
		for i, v := range dst {
			if math.IsNaN(float64(v)) || v == 0 {
				t.Fatalf("ch=%d dst[%d] = %v", ch, i, v)
			}
		}
	}
}

func skipIfNoNativeDecoder(t testing.TB) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skipf("no native OS decoder on %s", runtime.GOOS)
	}
}

func readAllSource(t interface {
	Helper()
	Fatalf(string, ...any)
}, src ggau.Source) []float32 {
	t.Helper()
	ch := src.Format().Channels
	var out []float32
	buf := make([]float32, 4096*ch)
	for {
		n, err := src.ReadFrames(context.Background(), buf)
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

func testdataPath(rel string) string {
	return filepath.Join("..", "..", rel)
}

func TestNativeDecodeCommonFormats(t *testing.T) {
	skipIfNoNativeDecoder(t)

	type tc struct {
		name       string
		rel        string
		wantRate   int
		wantCh     int
		darwinOnly bool
	}
	cases := []tc{
		{"m4a_stereo", "codec/aac/testdata/stereo.m4a", 44100, 2, false},
		{"m4a_mono", "codec/aac/testdata/mono.m4a", 48000, 1, false},
		{"m4a_surround_6ch", "codec/aac/testdata/surround.m4a", 48000, 2, false},
		{"adts_stereo", "codec/aac/testdata/stereo.aac", 44100, 2, false},
		{"adts_he", "codec/aac/testdata/he.aac", 44100, 2, false},
		{"adts_hev2", "codec/aac/testdata/hev2.aac", 44100, 2, true},
		{"mp3_stereo", "codec/mp3/testdata/stereo.mp3", 48000, 2, false},
		{"mp3_mono", "codec/mp3/testdata/mono.mp3", 44100, 1, false},
		{"flac_stereo24", "codec/flac/testdata/stereo24.flac", 48000, 2, false},
		{"flac_mono16", "codec/flac/testdata/mono16.flac", 44100, 1, false},
		{"opus_stereo", "codec/opus/testdata/stereo.opus", 48000, 2, true},
		{"opus_surround", "codec/opus/testdata/surround.opus", 48000, 2, true},
		{"vorbis_stereo", "codec/vorbis/testdata/stereo.ogg", 48000, 2, true},
	}

	for _, c := range cases {
		if c.darwinOnly && runtime.GOOS != "darwin" {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			path := testdataPath(c.rel)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			// 1. Open(path)
			rFile, err := Open(path)
			if err != nil {
				if errors.Is(err, ErrUnsupported) {
					t.Skipf("format unsupported by OS: %v", err)
				}
				t.Fatalf("Open(%s): %v", path, err)
			}
			defer rFile.Close()

			if rFile.Format() != (ggau.Format{SampleRate: c.wantRate, Channels: c.wantCh}) {
				t.Fatalf("Open Format = %v, want %d Hz %d ch", rFile.Format(), c.wantRate, c.wantCh)
			}
			pcmFile := readAllSource(t, rFile)
			if len(pcmFile) == 0 {
				t.Fatal("Open decoded 0 samples")
			}

			// Verify mid-file SeekFrame when the OS source supports seeking.
			totalFrames := int64(len(pcmFile) / c.wantCh)
			if rFile.CanSeek() && totalFrames >= 4096 {
				target := totalFrames / 2
				err := rFile.SeekFrame(context.Background(), target)
				if errors.Is(err, ErrUnsupported) {
					// Some OS demuxers (e.g. Windows FLAC without SEEKTABLE)
					// reject seeking only at seek time.
				} else if err != nil {
					t.Fatalf("SeekFrame(%d): %v", target, err)
				} else {
					tail := readAllSource(t, rFile)
					if len(tail) == 0 {
						t.Fatal("SeekFrame decoded 0 samples")
					}
					// Seeking should land close to the target length (compressed OS
					// decoders can differ by a small priming/packet margin).
					wantTailFrames := totalFrames - target
					gotTailFrames := int64(len(tail) / c.wantCh)
					diff := gotTailFrames - wantTailFrames
					if diff < 0 {
						diff = -diff
					}
					if diff > 4096 {
						t.Fatalf("SeekFrame(%d): got %d tail frames, want ~%d", target, gotTailFrames, wantTailFrames)
					}
				}
			}

			// 2. NewReader(seekable bytes.Reader)
			rMem, err := NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("NewReader(bytes.Reader): %v", err)
			}
			defer rMem.Close()
			if rMem.Format() != rFile.Format() {
				t.Fatalf("NewReader Format = %v, want %v", rMem.Format(), rFile.Format())
			}
			pcmMem := readAllSource(t, rMem)
			if len(pcmMem) != len(pcmFile) {
				t.Fatalf("NewReader decoded %d samples, Open decoded %d", len(pcmMem), len(pcmFile))
			}

			// 3. NewReader(non-seekable stream)
			rStream, err := NewReader(struct{ io.Reader }{bytes.NewReader(data)}, Hint(filepath.Ext(path)))
			if err != nil {
				t.Fatalf("NewReader(stream): %v", err)
			}
			defer rStream.Close()
			pcmStream := readAllSource(t, rStream)
			if len(pcmStream) != len(pcmFile) {
				t.Fatalf("stream decoded %d samples, Open decoded %d", len(pcmStream), len(pcmFile))
			}
		})
	}
}

func TestNativeMatchesPureGoFLACAndAAC(t *testing.T) {
	skipIfNoNativeDecoder(t)

	// Lossless FLAC comparison: must match near bit-exact (SNR > 80 dB).
	t.Run("flac_stereo24", func(t *testing.T) {
		path := testdataPath("codec/flac/testdata/stereo24.flac")
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		refR, err := flac.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		ref := readAllSource(t, refR)

		natR, err := Open(path)
		if err != nil {
			if errors.Is(err, ErrUnsupported) {
				t.Skip(err)
			}
			t.Fatal(err)
		}
		defer natR.Close()
		got := readAllSource(t, natR)
		if len(got) != len(ref) {
			t.Fatalf("len=%d, want %d", len(got), len(ref))
		}
		if snr := snrDB(ref, got, 0); snr < 80 {
			t.Fatalf("FLAC SNR = %.1f dB, want >= 80 dB", snr)
		}
	})

	// AAC-LC M4A comparison against pure-Go codec/aac.
	t.Run("aac_stereo_m4a", func(t *testing.T) {
		path := testdataPath("codec/aac/testdata/stereo.m4a")
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		refR, err := aac.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		ref := readAllSource(t, refR)

		natR, err := Open(path)
		if err != nil {
			if errors.Is(err, ErrUnsupported) {
				t.Skip(err)
			}
			t.Fatal(err)
		}
		defer natR.Close()
		got := readAllSource(t, natR)
		if len(got) == 0 {
			t.Fatal("decoded 0 samples")
		}
		// macOS ExtAudioFile trims gapless identically to codec/aac; check high SNR.
		if len(got) == len(ref) {
			if snr := snrDB(ref, got, 1024); snr < 50 {
				t.Fatalf("AAC SNR = %.1f dB, want >= 50 dB", snr)
			}
		}
	})
}

func makeTestWAV(t *testing.T, rate, ch, frames int) (string, []float32) {
	t.Helper()
	pcm := make([]float32, frames*ch)
	for i := range frames {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		for c := range ch {
			pcm[i*ch+c] = v
		}
	}
	path := filepath.Join(t.TempDir(), "tone.wav")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := wav.NewWriter(f, wav.As(wav.PCM16))
	if err := w.Start(ggau.Format{SampleRate: rate, Channels: ch}); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := w.WriteBlock(ggau.Block{Samples: pcm}); err != nil {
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
	return path, pcm
}

// TestDarwinOSOnlyFormats verifies formats unsupported by pure-Go decoders:
// ALAC (.m4a), AIFF (.aiff), and CAF (.caf).
func TestDarwinOSOnlyFormats(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin only")
	}
	afconvert, err := exec.LookPath("afconvert")
	if err != nil {
		t.Skip("afconvert not installed")
	}
	wavPath, ref := makeTestWAV(t, 48000, 2, 24000)

	formats := []struct {
		name string
		ext  string
		args []string
	}{
		{"alac", ".m4a", []string{"-f", "m4af", "-d", "alac"}},
		{"aiff", ".aiff", []string{"-f", "AIFF", "-d", "BEI16"}},
		{"caf", ".caf", []string{"-f", "caff", "-d", "LEI16"}},
	}
	for _, fm := range formats {
		t.Run(fm.name, func(t *testing.T) {
			outPath := filepath.Join(t.TempDir(), fm.name+fm.ext)
			cmdArgs := append(append([]string{}, fm.args...), wavPath, outPath)
			if out, err := exec.Command(afconvert, cmdArgs...).CombinedOutput(); err != nil {
				t.Fatalf("afconvert %s: %v\n%s", fm.name, err, out)
			}

			r, err := Open(outPath)
			if err != nil {
				t.Fatalf("Open(%s): %v", fm.name, err)
			}
			defer r.Close()
			if r.Format() != (ggau.Format{SampleRate: 48000, Channels: 2}) {
				t.Fatalf("Format = %v", r.Format())
			}
			got := readAllSource(t, r)
			if len(got) != len(ref) {
				t.Fatalf("len=%d, want %d", len(got), len(ref))
			}
			if snr := snrDB(ref, got, 0); snr < 80 {
				t.Fatalf("%s SNR = %.1f dB, want >= 80 dB", fm.name, snr)
			}

			// Also verify NewReader with non-zero base offset in bytes.Reader.
			raw, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatal(err)
			}
			prefixed := append([]byte("JUNK_PREFIX"), raw...)
			br := bytes.NewReader(prefixed)
			if _, err := br.Seek(int64(len("JUNK_PREFIX")), io.SeekStart); err != nil {
				t.Fatal(err)
			}
			r2, err := NewReader(br)
			if err != nil {
				t.Fatalf("NewReader(%s, offset): %v", fm.name, err)
			}
			defer r2.Close()
			got2 := readAllSource(t, r2)
			if len(got2) != len(ref) {
				t.Fatalf("NewReader len=%d, want %d", len(got2), len(ref))
			}
		})
	}
}

func TestNativeConcurrentAndPlayerIntegration(t *testing.T) {
	skipIfNoNativeDecoder(t)

	wavPath, ref := makeTestWAV(t, 48000, 2, 24000)

	// 8 concurrent decoders under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := Open(wavPath)
			if err != nil {
				errs <- err
				return
			}
			defer r.Close()
			buf := make([]float32, 4096*2)
			total := 0
			for {
				n, rerr := r.ReadFrames(context.Background(), buf)
				total += n
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					errs <- rerr
					return
				}
			}
			if total != 24000 {
				errs <- errors.New("wrong frame count")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if errors.Is(err, ErrUnsupported) {
			t.Skip(err)
		}
		t.Fatal(err)
	}

	// Play through ggau.Engine on ggautest.World.
	r, err := Open(wavPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()

	p := eng.NewPlayer(r)
	defer p.Close()
	p.Play()
	w.Advance(600 * time.Millisecond)
	heard := w.Speaker("").Take()
	if len(heard) < len(ref) {
		t.Fatalf("heard %d samples < %d", len(heard), len(ref))
	}
	// Verify audible signal reached speaker.
	var peak float32
	for _, v := range heard {
		if a := float32(math.Abs(float64(v))); a > peak {
			peak = a
		}
	}
	if peak < 0.2 {
		t.Fatalf("speaker peak = %v, want >= 0.2", peak)
	}
}

func TestHomunNativeReaderChunkingAndSeek(t *testing.T) {
	skipIfNoNativeDecoder(t)

	wavPath, ref := makeTestWAV(t, 48000, 2, 16000)
	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatal(err)
	}

	homun.Check(t, func(t *homun.T) {
		useFile := t.Draw("useFile", gen.Bool())
		var r *Reader
		var err error
		if useFile {
			r, err = Open(wavPath)
		} else {
			r, err = NewReader(bytes.NewReader(raw))
		}
		if err != nil {
			if errors.Is(err, ErrUnsupported) {
				t.Skip("unsupported")
			}
			t.Fatalf("open: %v", err)
		}
		defer r.Close()

		var got []float32
		ctx := t.Context()
		for {
			chunk := t.Draw("chunk", gen.IntRangeEdges(1, 2000, 1, 7, 512))
			buf := make([]float32, chunk*2)
			n, rerr := r.ReadFrames(ctx, buf)
			got = append(got, buf[:n*2]...)
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("ReadFrames: %v", rerr)
			}
		}
		t.Always("len_match", len(got) == len(ref))

		// Random seek and read tail.
		target := int64(t.Draw("seekTarget", gen.IntRange(0, 16000)))
		if err := r.SeekFrame(ctx, target); err != nil {
			t.Fatalf("SeekFrame(%d): %v", target, err)
		}
		tail := readAllSource(t, r)
		t.Always("seek_tail_len", len(tail) == int(16000-target)*2)
		if len(tail) > 0 {
			t.Always("seek_snr", snrDB(ref[int(target)*2:], tail, 0) > 70)
		}
	}, homun.WithChecks(25))
}
