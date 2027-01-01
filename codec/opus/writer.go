package opus

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
	pionopus "github.com/pion/opus"
)

const (
	// encFrameSize is one 20 ms Opus frame at 48 kHz.
	encFrameSize = rate * 20 / 1000
	// encPreSkip is the CELT 2.5 ms MDCT overlap lookahead at 48 kHz.
	encPreSkip = 120
	// encMaxPacket is the maximum byte length of a single 20 ms Opus packet.
	encMaxPacket = 4000
	// pagePacketsTarget flushes an Ogg page roughly once per second (50 * 20 ms).
	pagePacketsTarget = 50
	minBitrate        = 6000
	maxBitrate        = 510000
)

// Option configures a Writer.
type Option func(*Writer)

// Bitrate sets the target bitrate in bits per second (6,000 to 510,000).
// Zero uses a default (64 kbps for mono, 128 kbps for stereo).
func Bitrate(bps int) Option { return func(w *Writer) { w.bitrate = bps } }

// SkipGaps leaves lost frames out, so the file is shorter than the time it
// covers. By default they are encoded as silence.
func SkipGaps() Option { return func(w *Writer) { w.skipGaps = true } }

const (
	writerIdle = iota
	writerOpen
	writerClosed
)

// Writer encodes an Ogg Opus audio stream (RFC 7845) in pure Go. It implements
// ggau.Sink and works on every platform.
//
// Opus always encodes at 48 kHz. Inputs at another sample rate are resampled
// to 48 kHz, and the original rate is recorded in the OpusHead header.
type Writer struct {
	w        io.Writer
	bitrate  int
	skipGaps bool

	format ggau.Format
	enc    *pionopus.Encoder
	rs     *mix.Resampler
	serial uint32
	seq    uint32
	state  int
	err    error

	frames48k int64     // total 48 kHz audio frames accepted (before pre-skip padding)
	granule   int64     // cumulative 48 kHz frames encoded into packets so far
	pending   []float32 // buffered 48 kHz interleaved samples (< encFrameSize frames)
	pktBuf    []byte
	rsOut     []float32
	clean     []float32
	zero      []float32

	// Buffered Ogg page being assembled.
	lacing   []byte
	body     []byte
	pagePkts int
	pageGran int64
	closing  bool
}

var _ ggau.Sink = (*Writer)(nil)

// NewWriter creates a Writer that encodes Ogg Opus audio to w. The caller
// still closes w after closing the Writer.
func NewWriter(w io.Writer, opts ...Option) *Writer {
	e := &Writer{w: w}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Start writes the Ogg OpusHead and OpusTags header pages.
func (e *Writer) Start(f ggau.Format) error {
	if e.state != writerIdle {
		return errors.New("opus: Start called twice")
	}
	if e.w == nil {
		return invalid("nil writer")
	}
	if !f.Valid() {
		return fmt.Errorf("opus: %w", ggau.ErrFormat)
	}
	if e.bitrate < 0 || (e.bitrate > 0 && (e.bitrate < minBitrate || e.bitrate > maxBitrate)) {
		return invalid("bitrate %d out of range [%d, %d]", e.bitrate, minBitrate, maxBitrate)
	}
	bps := e.bitrate
	if bps == 0 {
		bps = 64000 * f.Channels
	}
	enc, err := pionopus.NewEncoder(
		pionopus.WithSampleRate(rate),
		pionopus.WithChannels(f.Channels),
		pionopus.WithBitrate(bps),
		pionopus.WithApplication(pionopus.ApplicationAudio),
		pionopus.WithVBR(true),
	)
	if err != nil {
		return fmt.Errorf("opus: create encoder: %w", err)
	}

	e.format = f
	e.enc = enc
	if f.SampleRate != rate {
		e.rs = mix.NewResampler(f.Channels, f.SampleRate, rate)
	}
	e.serial = rand.Uint32()
	if e.serial == 0 {
		e.serial = 1
	}
	e.pktBuf = make([]byte, encMaxPacket)
	e.pending = make([]float32, 0, encFrameSize*f.Channels)

	// Page 0: OpusHead (RFC 7845, section 5.1).
	var head [19]byte
	copy(head[0:8], "OpusHead")
	head[8] = 1
	head[9] = byte(f.Channels)
	binary.LittleEndian.PutUint16(head[10:12], encPreSkip)
	binary.LittleEndian.PutUint32(head[12:16], uint32(f.SampleRate))
	binary.LittleEndian.PutUint16(head[16:18], 0) // output gain = 0 dB
	head[18] = 0                                  // channel mapping family 0
	if err := e.writeSinglePage(flagFirst, 0, head[:]); err != nil {
		e.state = writerClosed
		return err
	}

	// Page 1: OpusTags (RFC 7845, section 5.2).
	const vendor = "ggau"
	tags := make([]byte, 8+4+len(vendor)+4)
	copy(tags[0:8], "OpusTags")
	binary.LittleEndian.PutUint32(tags[8:12], uint32(len(vendor)))
	copy(tags[12:], vendor)
	binary.LittleEndian.PutUint32(tags[12+len(vendor):], 0)
	if err := e.writeSinglePage(0, 0, tags); err != nil {
		e.state = writerClosed
		return err
	}

	e.state = writerOpen
	return nil
}

// WriteBlock encodes any gap before b as silence (unless SkipGaps was set) and
// then encodes b.Samples. Non-finite samples become 0.
func (e *Writer) WriteBlock(b ggau.Block) error {
	if e.state != writerOpen {
		return fmt.Errorf("opus: %w", ggau.ErrClosed)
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
	if err := e.feedInput(pcm); err != nil {
		e.err = err
		return err
	}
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
		if err := e.feedInput(e.zero[:int(n)*ch]); err != nil {
			return err
		}
		frames -= n
	}
	return nil
}

func (e *Writer) feedInput(pcm []float32) error {
	if e.rs == nil {
		return e.feed48k(pcm)
	}
	ch := e.format.Channels
	if len(e.rsOut) == 0 {
		e.rsOut = make([]float32, 4096*ch)
	}
	for len(pcm) > 0 {
		wrote, consumed := e.rs.Process(e.rsOut, pcm)
		pcm = pcm[consumed*ch:]
		if wrote > 0 {
			if err := e.feed48k(e.rsOut[:wrote*ch]); err != nil {
				return err
			}
		}
		if consumed == 0 && wrote == 0 {
			break
		}
	}
	return nil
}

func (e *Writer) feed48k(pcm []float32) error {
	ch := e.format.Channels
	e.frames48k += int64(len(pcm) / ch)
	frameSamples := encFrameSize * ch

	for len(pcm) > 0 {
		if len(e.pending) == 0 && len(pcm) >= frameSamples {
			if err := e.encodeFrame(pcm[:frameSamples]); err != nil {
				return err
			}
			pcm = pcm[frameSamples:]
			continue
		}
		take := min(frameSamples-len(e.pending), len(pcm))
		e.pending = append(e.pending, pcm[:take]...)
		pcm = pcm[take:]
		if len(e.pending) == frameSamples {
			if err := e.encodeFrame(e.pending); err != nil {
				return err
			}
			e.pending = e.pending[:0]
		}
	}
	return nil
}

func (e *Writer) encodeFrame(frame []float32) error {
	n, err := e.enc.EncodeFloat32(frame, e.pktBuf)
	if err != nil {
		return fmt.Errorf("opus: encode frame: %w", err)
	}
	e.granule += encFrameSize
	return e.addPacket(e.pktBuf[:n], e.granule)
}

func (e *Writer) addPacket(pkt []byte, granule int64) error {
	segs := len(pkt)/255 + 1
	if segs > 255 {
		return fmt.Errorf("opus: packet too large for one Ogg page (%d bytes)", len(pkt))
	}
	if len(e.lacing)+segs > 255 {
		if err := e.flushPage(0, e.pageGran); err != nil {
			return err
		}
	}
	rem := len(pkt)
	for rem >= 255 {
		e.lacing = append(e.lacing, 255)
		rem -= 255
	}
	e.lacing = append(e.lacing, byte(rem))
	e.body = append(e.body, pkt...)
	e.pagePkts++
	e.pageGran = granule
	if !e.closing && e.pagePkts >= pagePacketsTarget {
		return e.flushPage(0, e.pageGran)
	}
	return nil
}

func (e *Writer) flushPage(flags byte, granule int64) error {
	if len(e.lacing) == 0 {
		return nil
	}
	if err := e.writePage(flags, granule, e.lacing, e.body); err != nil {
		return err
	}
	e.lacing = e.lacing[:0]
	e.body = e.body[:0]
	e.pagePkts = 0
	return nil
}

func (e *Writer) writeSinglePage(flags byte, granule int64, payload []byte) error {
	var lacing [16]byte
	l := lacing[:0]
	rem := len(payload)
	for rem >= 255 {
		l = append(l, 255)
		rem -= 255
	}
	l = append(l, byte(rem))
	return e.writePage(flags, granule, l, payload)
}

func (e *Writer) writePage(flags byte, granule int64, lacing, body []byte) error {
	page := make([]byte, pageHeader+len(lacing)+len(body))
	copy(page[0:4], "OggS")
	page[4] = 0 // stream_structure_version
	page[5] = flags
	binary.LittleEndian.PutUint64(page[6:14], uint64(granule))
	binary.LittleEndian.PutUint32(page[14:18], e.serial)
	binary.LittleEndian.PutUint32(page[18:22], e.seq)
	// page[22:26] = checksum (zero while computing)
	page[26] = byte(len(lacing))
	copy(page[pageHeader:], lacing)
	copy(page[pageHeader+len(lacing):], body)
	binary.LittleEndian.PutUint32(page[22:26], checksum(page))
	if _, err := e.w.Write(page); err != nil {
		return fmt.Errorf("opus: write Ogg page: %w", err)
	}
	e.seq++
	return nil
}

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

// Close flushes remaining samples, writes the final end-of-stream Ogg page
// with the exact final granule position, and completes the stream. It does not
// close the underlying io.Writer. Safe to call more than once, and safe even
// if Start was never called or failed.
func (e *Writer) Close() error {
	was := e.state
	e.state = writerClosed
	if was != writerOpen || e.err != nil {
		return nil
	}

	ch := e.format.Channels
	e.closing = true
	// Drain any remaining samples from the resampler.
	if e.rs != nil {
		if len(e.rsOut) == 0 {
			e.rsOut = make([]float32, 4096*ch)
		}
		for {
			wrote := e.rs.Drain(e.rsOut)
			if wrote == 0 {
				break
			}
			if err := e.feed48k(e.rsOut[:wrote*ch]); err != nil {
				return fmt.Errorf("opus: flush resampler: %w", err)
			}
		}
	}

	finalGranule := encPreSkip + e.frames48k
	// Pad with zeros so the encoder emits enough frames to cover preSkip + frames48k
	// (and at least one packet for a 0-frame recording per RFC 7845).
	needFrames := finalGranule - e.granule
	if needFrames <= 0 && e.granule == 0 {
		needFrames = encFrameSize
	}
	if needFrames > 0 {
		frameSamples := encFrameSize * ch
		// First finish any partial pending frame, then pad whole zero frames.
		remToEmit := needFrames
		if len(e.pending) > 0 {
			pad := make([]float32, frameSamples-len(e.pending))
			e.pending = append(e.pending, pad...)
			if err := e.encodeFrame(e.pending); err != nil {
				return fmt.Errorf("opus: flush encoder: %w", err)
			}
			e.pending = e.pending[:0]
			remToEmit -= encFrameSize
		}
		if remToEmit > 0 {
			zeros := make([]float32, frameSamples)
			for remToEmit > 0 {
				if err := e.encodeFrame(zeros); err != nil {
					return fmt.Errorf("opus: flush encoder: %w", err)
				}
				remToEmit -= encFrameSize
			}
		}
	}

	// If no audio packets remain buffered for the EOS page (the previous page
	// flushed right on a pagePacketsTarget boundary), emit one final padding
	// packet carrying the exact finalGranule so EOS sits on a valid audio page.
	if len(e.lacing) == 0 {
		zeros := make([]float32, encFrameSize*ch)
		if err := e.encodeFrame(zeros); err != nil {
			return fmt.Errorf("opus: write EOS packet: %w", err)
		}
	}
	if err := e.flushPage(flagLast, finalGranule); err != nil {
		return fmt.Errorf("opus: complete file: %w", err)
	}
	return nil
}
