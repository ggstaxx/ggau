// Package native decodes audio files using the operating system's built-in
// codecs: AudioToolbox (ExtAudioFile) on macOS and Media Foundation
// (IMFSourceReader) on Windows. It builds without cgo.
//
// A Reader implements ggau.Source, ggau.Seeker, ggau.Sized and io.Closer.
// Unlike the pure-Go codec packages, a Reader holds OS resources and should be
// closed when no longer needed.
//
// Formats with 3 to 8 channels are mixed down to stereo. On platforms without a
// supported system codec backend (such as Linux, BSD or js/wasm), Open and
// NewReader return ErrUnsupported.
package native

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/ggstaxx/ggau"
)

var (
	// ErrInvalid reports data that is not a readable audio file or stream.
	ErrInvalid = errors.New("invalid audio file")

	// ErrUnsupported reports a platform, container, codec or operation that
	// this package does not support.
	ErrUnsupported = ggau.ErrUnsupported
)

const (
	// maxStreamBytes bounds how much of a non-seekable io.Reader (or a Windows
	// memory stream) NewReader will buffer into memory.
	maxStreamBytes = 256 << 20
	maxRate        = 1 << 20
)

// Option configures Open or NewReader.
type Option func(*options)

type options struct {
	hint string
}

// Hint provides a file extension or format hint (such as ".m4a", "mp3", ".aac",
// ".flac", ".alac", ".aiff", ".caf", ".wma") to help the OS demuxer identify a
// stream passed to NewReader.
func Hint(ext string) Option {
	return func(o *options) { o.hint = normalizeHint(ext) }
}

func normalizeHint(ext string) string {
	ext = strings.TrimSpace(strings.ToLower(ext))
	if ext == "" {
		return ""
	}
	if i := strings.LastIndexByte(ext, '.'); i >= 0 {
		ext = ext[i+1:]
	}
	return ext
}

// decoderBackend is implemented per OS (AudioToolbox on macOS, Media Foundation
// on Windows) and mocked in cross-platform unit tests.
type decoderBackend interface {
	format() ggau.Format
	frames() (n int64, known bool)
	canSeek() bool
	read(ctx context.Context, dst []float32) (frames int, err error)
	seek(frame int64) error
	close() error
}

var (
	openFileBackend   = openPlatformFile
	openReaderBackend = openPlatformReader
)

// Reader decodes audio through the operating system's native codec framework.
// It implements ggau.Source, ggau.Seeker, ggau.Sized and io.Closer.
type Reader struct {
	mu        sync.Mutex
	dec       decoderBackend
	cleanup   runtime.Cleanup
	format    ggau.Format
	frames    int64 // -1 if unknown
	seekOK    bool
	pos       int64
	afterSeek bool // true after SeekFrame until at least one frame is read
	atEOF     bool
	closed    bool
	err       error // sticky until a seek
}

var (
	_ ggau.Source = (*Reader)(nil)
	_ ggau.Seeker = (*Reader)(nil)
	_ ggau.Sized  = (*Reader)(nil)
	_ io.Closer   = (*Reader)(nil)
)

// Open opens the audio file at path using the OS codec backend.
func Open(path string, opts ...Option) (*Reader, error) {
	if path == "" {
		return nil, invalid("empty path")
	}
	var cfg options
	for _, o := range opts {
		o(&cfg)
	}
	dec, err := openFileBackend(path, cfg)
	if err != nil {
		return nil, err
	}
	return newReaderFromBackend(dec)
}

// NewReader opens an audio stream from r using the OS codec backend. The Reader
// never closes r.
//
// On macOS, a seekable reader (io.ReadSeeker) is streamed directly via
// AudioFile callbacks without buffering the whole file in memory; non-seekable
// readers are buffered up to 256 MiB. On Windows, the stream is buffered into a
// Media Foundation memory byte stream (up to 256 MiB); use Open for large files
// on disk.
func NewReader(r io.Reader, opts ...Option) (*Reader, error) {
	if r == nil {
		return nil, invalid("nil reader")
	}
	var cfg options
	for _, o := range opts {
		o(&cfg)
	}
	dec, err := openReaderBackend(r, cfg)
	if err != nil {
		return nil, err
	}
	return newReaderFromBackend(dec)
}

func newReaderFromBackend(dec decoderBackend) (*Reader, error) {
	f := dec.format()
	if !f.Valid() || f.SampleRate > maxRate {
		_ = dec.close()
		return nil, unsupported("format %d Hz, %d channels", f.SampleRate, f.Channels)
	}
	frames := int64(-1)
	if n, known := dec.frames(); known && n >= 0 {
		frames = n
	}
	r := &Reader{
		dec:    dec,
		format: f,
		frames: frames,
		seekOK: dec.canSeek(),
	}
	r.cleanup = runtime.AddCleanup(r, func(b decoderBackend) { _ = b.close() }, dec)
	return r, nil
}

// Format implements ggau.Source.
func (r *Reader) Format() ggau.Format { return r.format }

// Frames implements ggau.Sized. It may be unknown until the stream reaches EOF.
func (r *Reader) Frames() (n int64, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(0, r.frames), r.frames >= 0
}

// CanSeek implements ggau.Seeker.
func (r *Reader) CanSeek() bool { return r.seekOK }

// ReadFrames implements ggau.Source. Non-finite samples become 0.
func (r *Reader) ReadFrames(ctx context.Context, dst []float32) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, fmt.Errorf("native: %w", ggau.ErrClosed)
	}
	ch := r.format.Channels
	dst = dst[:len(dst)/ch*ch]
	for len(dst) >= ch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if r.atEOF {
			return n, io.EOF
		}
		if r.err != nil {
			return n, r.err
		}
		got, rerr := r.dec.read(ctx, dst)
		if got > 0 {
			sanitize(dst[:got*ch])
			dst = dst[got*ch:]
			n += got
			r.pos += int64(got)
			r.afterSeek = false
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if !r.afterSeek {
					r.frames = r.pos
				}
				r.atEOF = true
				return n, io.EOF
			}
			if ctx.Err() != nil && errors.Is(rerr, ctx.Err()) {
				return n, ctx.Err()
			}
			r.err = classifyErr(rerr)
			return n, r.err
		}
		if got == 0 {
			if !r.afterSeek {
				r.frames = r.pos
			}
			r.atEOF = true
			return n, io.EOF
		}
	}
	return n, nil
}

// SeekFrame implements ggau.Seeker. Seeking past the end moves to EOF.
func (r *Reader) SeekFrame(ctx context.Context, target int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return fmt.Errorf("native: %w", ggau.ErrClosed)
	}
	if !r.seekOK {
		return unsupported("seek in a non-seekable stream")
	}
	if target < 0 {
		return errors.New("native: seek to a negative frame")
	}
	if r.frames >= 0 && target >= r.frames {
		r.err = nil
		r.pos = r.frames
		r.afterSeek = false
		r.atEOF = true
		return nil
	}
	if err := r.dec.seek(target); err != nil {
		if errors.Is(err, io.EOF) {
			r.err = nil
			if r.frames >= 0 {
				r.pos = r.frames
			} else {
				r.pos = target
				r.afterSeek = true
			}
			r.atEOF = true
			return nil
		}
		// A rejected unsupported seek leaves the stream readable; do not poison r.err.
		if errors.Is(err, ErrUnsupported) {
			return err
		}
		r.err = classifyErr(err)
		return r.err
	}
	r.err = nil
	r.pos = target
	r.afterSeek = true
	r.atEOF = false
	return nil
}

// Close releases the underlying OS decoder resources. Safe to call more than
// once.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.cleanup.Stop()
	if r.dec == nil {
		return nil
	}
	return r.dec.close()
}

func sanitize(s []float32) {
	for i, v := range s {
		if v-v != 0 {
			s[i] = 0
		}
	}
}

// readBounded reads all of r up to limit bytes.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, unsupported("stream exceeds %d bytes", limit)
	}
	if len(data) == 0 {
		return nil, invalid("empty stream")
	}
	return data, nil
}

// sniffExt guesses a file extension from the leading bytes of an audio stream.
func sniffExt(head []byte) string {
	switch {
	case len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return "wav"
	case len(head) >= 12 && string(head[0:4]) == "RF64" && string(head[8:12]) == "WAVE":
		return "wav"
	case len(head) >= 12 && string(head[0:4]) == "FORM" && (string(head[8:12]) == "AIFF" || string(head[8:12]) == "AIFC"):
		return "aiff"
	case len(head) >= 4 && string(head[0:4]) == "caff":
		return "caf"
	case len(head) >= 4 && string(head[0:4]) == "fLaC":
		return "flac"
	case len(head) >= 4 && string(head[0:4]) == "OggS":
		if bytes.Contains(head[:min(len(head), 64)], []byte("OpusHead")) {
			return "opus"
		}
		return "ogg"
	case len(head) >= 8 && (string(head[4:8]) == "ftyp" || string(head[4:8]) == "moov" || string(head[4:8]) == "mdat"):
		return "m4a"
	case len(head) >= 16 && bytes.Equal(head[0:16], []byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11, 0xa6, 0xd9, 0x00, 0xaa, 0x00, 0x62, 0xce, 0x6c}):
		return "wma"
	case len(head) >= 3 && string(head[0:3]) == "ID3":
		return "mp3"
	case len(head) >= 2 && head[0] == 0xff && head[1]&0xf6 == 0xf0:
		// ADTS sync word: 12-bit 0xfff, layer == 00.
		return "aac"
	case len(head) >= 2 && head[0] == 0xff && head[1]&0xe0 == 0xe0 && head[1]&0x06 != 0:
		// MPEG Audio Layer I/II/III sync word.
		return "mp3"
	case len(head) >= 2 && head[0] == 0x0b && head[1] == 0x77:
		return "ac3"
	}
	return ""
}

// downmixMatrix returns per-channel [left, right] gains for mixing 3..8 WAVE-
// ordered channels down to stereo (matching codec/opus and codec/aac).
func downmixMatrix(channels int) [][2]float32 {
	const (
		half   = 0.5
		center = math.Sqrt2 / 2
		wide   = 0.8660254037844386 // sqrt(3)/2
	)
	left, right, mid := [2]float32{1, 0}, [2]float32{0, 1}, [2]float32{center, center}
	sideL, sideR, back := [2]float32{wide, half}, [2]float32{half, wide}, [2]float32{wide * center, wide * center}
	var m [][2]float32
	total := float32(2)
	switch channels {
	case 3:
		m, total = [][2]float32{left, right, mid}, 1
	case 4:
		m, total = [][2]float32{left, right, sideL, sideR}, 1
	case 5:
		m = [][2]float32{left, right, mid, sideL, sideR}
	case 6:
		m = [][2]float32{left, right, mid, mid, sideL, sideR}
	case 7:
		// WAVE 6.1 order: FL, FR, FC, LFE, BC, SL, SR.
		m = [][2]float32{left, right, mid, mid, back, sideL, sideR}
	case 8:
		m = [][2]float32{left, right, mid, mid, sideL, sideR, sideL, sideR}
	default:
		return nil
	}
	var sum float32
	for _, g := range m {
		sum += g[0]
	}
	for i := range m {
		m[i][0] *= total / sum
		m[i][1] *= total / sum
	}
	return m
}

func mixToStereo(dst, src []float32, inCh int, mat [][2]float32) {
	frames := len(src) / inCh
	clear(dst[:frames*2])
	for f := range frames {
		base := f * inCh
		var l, r float32
		for c := range inCh {
			v := src[base+c]
			l += v * mat[c][0]
			r += v * mat[c][1]
		}
		dst[2*f] = l
		dst[2*f+1] = r
	}
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("native: %w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("native: %s: %w", fmt.Sprintf(format, args...), ErrUnsupported)
}

func classifyErr(err error) error {
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrUnsupported) || errors.Is(err, ggau.ErrClosed) || errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fmt.Errorf("native: %w: %w", ErrInvalid, err)
}
