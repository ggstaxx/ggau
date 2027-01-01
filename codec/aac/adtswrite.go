package aac

import (
	"fmt"
	"io"

	"github.com/ggstaxx/ggau"
)

const maxADTSFrame = (1 << 13) - 1

// adtsMuxer frames raw AAC-LC access units with 7-byte ADTS headers.
type adtsMuxer struct {
	w        io.Writer
	srIdx    int
	channels int
	buf      []byte
}

func newADTSMuxer(w io.Writer) *adtsMuxer {
	return &adtsMuxer{w: w}
}

func (m *adtsMuxer) start(f ggau.Format, _ []byte, _ int) error {
	idx := sampleRateIndex(f.SampleRate)
	if idx < 0 {
		return unsupported("ADTS sample rate %d Hz", f.SampleRate)
	}
	m.srIdx = idx
	m.channels = f.Channels
	return nil
}

func (m *adtsMuxer) writeUnit(unit []byte) error {
	if len(unit) == 0 {
		return nil
	}
	frameLen := adtsHeader + len(unit)
	if frameLen > maxADTSFrame {
		return fmt.Errorf("aac: ADTS frame too large (%d bytes)", frameLen)
	}
	if cap(m.buf) < frameLen {
		m.buf = make([]byte, frameLen)
	}
	frame := m.buf[:frameLen]
	// MPEG-4 (ID=0), layer=0, protection_absent=1, profile=AAC-LC (1 = 2-1).
	frame[0] = 0xff
	frame[1] = 0xf1
	frame[2] = byte(1<<6) | byte(m.srIdx<<2) | byte((m.channels>>2)&1)
	frame[3] = byte((m.channels&3)<<6) | byte((frameLen>>11)&3)
	frame[4] = byte((frameLen >> 3) & 0xff)
	frame[5] = byte((frameLen&7)<<5) | 0x1f
	frame[6] = 0xfc
	copy(frame[adtsHeader:], unit)
	if _, err := m.w.Write(frame); err != nil {
		return fmt.Errorf("aac: write ADTS frame: %w", err)
	}
	return nil
}

func (m *adtsMuxer) finish(_, _, _ int64) error { return nil }
