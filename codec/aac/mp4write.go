package aac

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/ggstaxx/ggau"
)

const (
	// mp4ChunkUnits is how many AAC access units are grouped into one MP4 chunk
	// in the sample-to-chunk table.
	mp4ChunkUnits = 64
	// mp4HeaderSize is len(ftyp) + 16 bytes reserved for the free+mdat header.
	mp4FtypSize = 28
	mp4MdatSlot = 16
	mp4DataOff  = mp4FtypSize + mp4MdatSlot
)

// mp4Muxer writes an ISO BMFF / Apple M4A file containing one AAC-LC track.
//
// It reserves 16 bytes before the audio data (an 8-byte "free" box followed by
// an 8-byte "mdat" header). If the audio exceeds 4 GiB, finish replaces all 16
// bytes with a 64-bit "mdat" header and writes a "co64" box instead of "stco".
type mp4Muxer struct {
	w       io.WriteSeeker
	base    int64
	format  ggau.Format
	asc     []byte
	bitrate int

	written int64    // bytes of raw AAC written into mdat
	sizes   []uint32 // size of each access unit
	chunks  []int64  // file-relative offset of each chunk
	maxUnit uint32
}

func newMP4Muxer(w io.WriteSeeker, base int64) *mp4Muxer {
	return &mp4Muxer{w: w, base: base}
}

func (m *mp4Muxer) start(f ggau.Format, asc []byte, bitrate int) error {
	m.format = f
	m.asc = append([]byte(nil), asc...)
	m.bitrate = bitrate

	// ftyp (28 bytes) + free (8 bytes) + placeholder mdat header (8 bytes).
	head := make([]byte, 0, mp4DataOff)
	head = appendBox(head, "ftyp", func(b []byte) []byte {
		b = append(b, "M4A "...)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = append(b, "M4A mp42isom"...)
		return b
	})
	head = binary.BigEndian.AppendUint32(head, 8)
	head = append(head, "free"...)
	head = binary.BigEndian.AppendUint32(head, 0)
	head = append(head, "mdat"...)

	if _, err := m.w.Write(head); err != nil {
		return fmt.Errorf("aac: write header: %w", err)
	}
	return nil
}

func (m *mp4Muxer) writeUnit(unit []byte) error {
	if len(unit) == 0 {
		return nil
	}
	if len(m.sizes) >= maxUnits {
		return unsupported("MP4 exceeds %d access units", maxUnits)
	}
	off := mp4DataOff + m.written
	n, err := m.w.Write(unit)
	m.written += int64(n)
	if err != nil {
		return fmt.Errorf("aac: write audio: %w", err)
	}
	if len(m.sizes)%mp4ChunkUnits == 0 {
		m.chunks = append(m.chunks, off)
	}
	sz := uint32(len(unit))
	m.sizes = append(m.sizes, sz)
	if sz > m.maxUnit {
		m.maxUnit = sz
	}
	return nil
}

func (m *mp4Muxer) finish(leading, trailing, frames int64) error {
	// Patch the mdat header in place without shifting any audio bytes.
	if m.written+8 <= math.MaxUint32 {
		if _, err := m.w.Seek(m.base+mp4FtypSize+8, io.SeekStart); err != nil {
			return err
		}
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(8+m.written))
		copy(hdr[4:8], "mdat")
		if _, err := m.w.Write(hdr[:]); err != nil {
			return err
		}
	} else {
		if _, err := m.w.Seek(m.base+mp4FtypSize, io.SeekStart); err != nil {
			return err
		}
		var hdr [16]byte
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "mdat")
		binary.BigEndian.PutUint64(hdr[8:16], uint64(16+m.written))
		if _, err := m.w.Write(hdr[:]); err != nil {
			return err
		}
	}
	if pos, err := m.w.Seek(0, io.SeekCurrent); err == nil && pos != m.base+mp4DataOff {
		return invalid("MP4 writer did not patch header in place (opened for appending?)")
	}

	if _, err := m.w.Seek(m.base+mp4DataOff+m.written, io.SeekStart); err != nil {
		return err
	}
	moov := m.buildMoov(leading, trailing, frames)
	_, err := m.w.Write(moov)
	return err
}

func (m *mp4Muxer) buildMoov(leading, trailing, frames int64) []byte {
	rate := uint32(m.format.SampleRate)
	allFrames := uint64(len(m.sizes)) * aacFrameSize
	playDur := uint64(max(0, frames))
	avgBitrate := uint32(max(0, m.bitrate))
	if allFrames > 0 {
		// Measured average bitrate when audio was written.
		if bps := uint64(m.written) * 8 * uint64(rate) / allFrames; bps > 0 && bps <= math.MaxUint32 {
			avgBitrate = uint32(bps)
		}
	}
	maxBitrate := max(avgBitrate, uint32(min(uint64(m.maxUnit)*8*uint64(rate)/aacFrameSize, math.MaxUint32)))

	return appendBox(nil, "moov", func(b []byte) []byte {
		b = appendMvhd(b, rate, playDur)
		b = appendBox(b, "trak", func(b []byte) []byte {
			b = appendTkhd(b, playDur)
			if leading > 0 || (playDur > 0 && playDur < allFrames) {
				b = appendEdts(b, playDur, leading)
			}
			b = appendBox(b, "mdia", func(b []byte) []byte {
				b = appendMdhd(b, rate, allFrames)
				b = appendHdlr(b, "soun", "SoundHandler")
				b = appendBox(b, "minf", func(b []byte) []byte {
					b = appendBox(b, "smhd", func(b []byte) []byte {
						return append(b, make([]byte, 8)...)
					})
					b = appendDinf(b)
					b = appendBox(b, "stbl", func(b []byte) []byte {
						b = m.appendStsd(b, maxBitrate, avgBitrate)
						b = m.appendStts(b)
						b = m.appendStsc(b)
						b = m.appendStsz(b)
						b = m.appendStco(b)
						return b
					})
					return b
				})
				return b
			})
			return b
		})
		if len(m.sizes) > 0 && leading+trailing+frames == int64(allFrames) {
			b = appendGaplessUdta(b, leading, trailing, frames)
		}
		return b
	})
}

func appendMvhd(dst []byte, timescale uint32, dur uint64) []byte {
	return appendBox(dst, "mvhd", func(b []byte) []byte {
		if dur <= math.MaxUint32 {
			b = append(b, 0, 0, 0, 0) // version 0, flags
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, timescale)
			b = binary.BigEndian.AppendUint32(b, uint32(dur))
		} else {
			b = append(b, 1, 0, 0, 0) // version 1, flags
			b = binary.BigEndian.AppendUint64(b, 0)
			b = binary.BigEndian.AppendUint64(b, 0)
			b = binary.BigEndian.AppendUint32(b, timescale)
			b = binary.BigEndian.AppendUint64(b, dur)
		}
		b = binary.BigEndian.AppendUint32(b, 0x00010000) // rate 1.0
		b = binary.BigEndian.AppendUint16(b, 0x0100)     // volume 1.0
		b = append(b, make([]byte, 10)...)               // reserved
		b = appendUnityMatrix(b)
		b = append(b, make([]byte, 24)...)      // pre_defined
		b = binary.BigEndian.AppendUint32(b, 2) // next_track_ID
		return b
	})
}

func appendTkhd(dst []byte, dur uint64) []byte {
	return appendBox(dst, "tkhd", func(b []byte) []byte {
		if dur <= math.MaxUint32 {
			b = append(b, 0, 0, 0, 3) // version 0, flags=enabled|in_movie
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, 1) // track_ID
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, uint32(dur))
		} else {
			b = append(b, 1, 0, 0, 3)
			b = binary.BigEndian.AppendUint64(b, 0)
			b = binary.BigEndian.AppendUint64(b, 0)
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint64(b, dur)
		}
		b = append(b, make([]byte, 8)...)            // reserved
		b = binary.BigEndian.AppendUint16(b, 0)      // layer
		b = binary.BigEndian.AppendUint16(b, 0)      // alternate_group
		b = binary.BigEndian.AppendUint16(b, 0x0100) // volume 1.0
		b = binary.BigEndian.AppendUint16(b, 0)      // reserved
		b = appendUnityMatrix(b)
		b = binary.BigEndian.AppendUint32(b, 0) // width
		b = binary.BigEndian.AppendUint32(b, 0) // height
		return b
	})
}

func appendEdts(dst []byte, dur uint64, mediaTime int64) []byte {
	return appendBox(dst, "edts", func(b []byte) []byte {
		return appendBox(b, "elst", func(b []byte) []byte {
			if dur <= math.MaxUint32 && mediaTime <= math.MaxInt32 {
				b = append(b, 0, 0, 0, 0)
				b = binary.BigEndian.AppendUint32(b, 1)
				b = binary.BigEndian.AppendUint32(b, uint32(dur))
				b = binary.BigEndian.AppendUint32(b, uint32(mediaTime))
			} else {
				b = append(b, 1, 0, 0, 0)
				b = binary.BigEndian.AppendUint32(b, 1)
				b = binary.BigEndian.AppendUint64(b, dur)
				b = binary.BigEndian.AppendUint64(b, uint64(mediaTime))
			}
			b = binary.BigEndian.AppendUint32(b, 0x00010000) // media_rate = 1.0
			return b
		})
	})
}

func appendMdhd(dst []byte, timescale uint32, dur uint64) []byte {
	return appendBox(dst, "mdhd", func(b []byte) []byte {
		if dur <= math.MaxUint32 {
			b = append(b, 0, 0, 0, 0)
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, 0)
			b = binary.BigEndian.AppendUint32(b, timescale)
			b = binary.BigEndian.AppendUint32(b, uint32(dur))
		} else {
			b = append(b, 1, 0, 0, 0)
			b = binary.BigEndian.AppendUint64(b, 0)
			b = binary.BigEndian.AppendUint64(b, 0)
			b = binary.BigEndian.AppendUint32(b, timescale)
			b = binary.BigEndian.AppendUint64(b, dur)
		}
		b = binary.BigEndian.AppendUint16(b, 0x55c4) // language "und"
		b = binary.BigEndian.AppendUint16(b, 0)
		return b
	})
}

func appendHdlr(dst []byte, handler, name string) []byte {
	return appendBox(dst, "hdlr", func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0) // version, flags
		b = binary.BigEndian.AppendUint32(b, 0)
		b = append(b, handler...)
		b = append(b, make([]byte, 12)...)
		b = append(b, name...)
		b = append(b, 0)
		return b
	})
}

func appendDinf(dst []byte) []byte {
	return appendBox(dst, "dinf", func(b []byte) []byte {
		return appendBox(b, "dref", func(b []byte) []byte {
			b = append(b, 0, 0, 0, 0)
			b = binary.BigEndian.AppendUint32(b, 1)
			return appendBox(b, "url ", func(b []byte) []byte {
				return append(b, 0, 0, 0, 1) // self-contained
			})
		})
	})
}

func (m *mp4Muxer) appendStsd(dst []byte, maxBitrate, avgBitrate uint32) []byte {
	return appendBox(dst, "stsd", func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0)
		b = binary.BigEndian.AppendUint32(b, 1)
		return appendBox(b, "mp4a", func(b []byte) []byte {
			b = append(b, make([]byte, 6)...)       // reserved
			b = binary.BigEndian.AppendUint16(b, 1) // data_reference_index
			b = append(b, make([]byte, 8)...)       // reserved
			b = binary.BigEndian.AppendUint16(b, uint16(m.format.Channels))
			b = binary.BigEndian.AppendUint16(b, 16) // samplesize
			b = binary.BigEndian.AppendUint32(b, 0)  // pre_defined + reserved
			var sr16 uint32
			if m.format.SampleRate <= math.MaxUint16 {
				sr16 = uint32(m.format.SampleRate) << 16
			}
			b = binary.BigEndian.AppendUint32(b, sr16)
			return appendEsds(b, m.asc, maxBitrate, avgBitrate)
		})
	})
}

func appendEsds(dst, asc []byte, maxBitrate, avgBitrate uint32) []byte {
	return appendBox(dst, "esds", func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0) // FullBox version/flags

		decSpec := appendDescriptor(nil, 0x05, asc)
		decCfgBody := make([]byte, 0, 13+len(decSpec))
		decCfgBody = append(decCfgBody, 0x40, 0x15, 0, 0, 0) // MPEG-4 Audio, audio stream, bufferSizeDB=0
		decCfgBody = binary.BigEndian.AppendUint32(decCfgBody, maxBitrate)
		decCfgBody = binary.BigEndian.AppendUint32(decCfgBody, avgBitrate)
		decCfgBody = append(decCfgBody, decSpec...)
		decCfg := appendDescriptor(nil, 0x04, decCfgBody)

		slCfg := appendDescriptor(nil, 0x06, []byte{0x02})

		esBody := make([]byte, 0, 3+len(decCfg)+len(slCfg))
		esBody = binary.BigEndian.AppendUint16(esBody, 1) // ES_ID
		esBody = append(esBody, 0)                        // flags
		esBody = append(esBody, decCfg...)
		esBody = append(esBody, slCfg...)
		return appendDescriptor(b, 0x03, esBody)
	})
}

func appendDescriptor(dst []byte, tag byte, body []byte) []byte {
	dst = append(dst, tag)
	n := len(body)
	// Base-128 variable-length encoding (4-byte form for sizes >= 128, 1-byte otherwise).
	if n < 0x80 {
		dst = append(dst, byte(n))
	} else {
		dst = append(dst,
			byte((n>>21)&0x7f)|0x80,
			byte((n>>14)&0x7f)|0x80,
			byte((n>>7)&0x7f)|0x80,
			byte(n&0x7f),
		)
	}
	return append(dst, body...)
}

func (m *mp4Muxer) appendStts(dst []byte) []byte {
	return appendBox(dst, "stts", func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0)
		if len(m.sizes) == 0 {
			return binary.BigEndian.AppendUint32(b, 0)
		}
		b = binary.BigEndian.AppendUint32(b, 1)
		b = binary.BigEndian.AppendUint32(b, uint32(len(m.sizes)))
		b = binary.BigEndian.AppendUint32(b, aacFrameSize)
		return b
	})
}

func (m *mp4Muxer) appendStsc(dst []byte) []byte {
	return appendBox(dst, "stsc", func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0)
		n := len(m.sizes)
		if n == 0 {
			return binary.BigEndian.AppendUint32(b, 0)
		}
		full := n / mp4ChunkUnits
		rem := n % mp4ChunkUnits
		switch {
		case full == 0:
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, uint32(rem))
			b = binary.BigEndian.AppendUint32(b, 1)
		case rem == 0:
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, mp4ChunkUnits)
			b = binary.BigEndian.AppendUint32(b, 1)
		default:
			b = binary.BigEndian.AppendUint32(b, 2)
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, mp4ChunkUnits)
			b = binary.BigEndian.AppendUint32(b, 1)
			b = binary.BigEndian.AppendUint32(b, uint32(full+1))
			b = binary.BigEndian.AppendUint32(b, uint32(rem))
			b = binary.BigEndian.AppendUint32(b, 1)
		}
		return b
	})
}

func (m *mp4Muxer) appendStsz(dst []byte) []byte {
	return appendBox(dst, "stsz", func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0)
		b = binary.BigEndian.AppendUint32(b, 0) // variable size
		b = binary.BigEndian.AppendUint32(b, uint32(len(m.sizes)))
		for _, sz := range m.sizes {
			b = binary.BigEndian.AppendUint32(b, sz)
		}
		return b
	})
}

func (m *mp4Muxer) appendStco(dst []byte) []byte {
	wide := len(m.chunks) > 0 && m.chunks[len(m.chunks)-1] > math.MaxUint32
	kind := "stco"
	if wide {
		kind = "co64"
	}
	return appendBox(dst, kind, func(b []byte) []byte {
		b = append(b, 0, 0, 0, 0)
		b = binary.BigEndian.AppendUint32(b, uint32(len(m.chunks)))
		for _, off := range m.chunks {
			if wide {
				b = binary.BigEndian.AppendUint64(b, uint64(off))
			} else {
				b = binary.BigEndian.AppendUint32(b, uint32(off))
			}
		}
		return b
	})
}

func appendGaplessUdta(dst []byte, leading, trailing, frames int64) []byte {
	tag := fmt.Sprintf(
		" 00000000 %08X %08X %016X 00000000 00000000 00000000 00000000 00000000 00000000 00000000 00000000",
		leading, trailing, frames,
	)
	return appendBox(dst, "udta", func(b []byte) []byte {
		return appendBox(b, "meta", func(b []byte) []byte {
			b = append(b, 0, 0, 0, 0) // FullBox version/flags
			b = appendBox(b, "hdlr", func(b []byte) []byte {
				b = append(b, 0, 0, 0, 0)
				b = binary.BigEndian.AppendUint32(b, 0)
				b = append(b, "mdirappl"...)
				b = append(b, make([]byte, 9)...)
				return b
			})
			return appendBox(b, "ilst", func(b []byte) []byte {
				return appendBox(b, "----", func(b []byte) []byte {
					b = appendBox(b, "mean", func(b []byte) []byte {
						return append(append(b, 0, 0, 0, 0), "com.apple.iTunes"...)
					})
					b = appendBox(b, "name", func(b []byte) []byte {
						return append(append(b, 0, 0, 0, 0), "iTunSMPB"...)
					})
					return appendBox(b, "data", func(b []byte) []byte {
						b = binary.BigEndian.AppendUint32(b, 1) // UTF-8
						b = binary.BigEndian.AppendUint32(b, 0)
						return append(b, tag...)
					})
				})
			})
		})
	})
}

func appendUnityMatrix(b []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, 0x00010000)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, 0x00010000)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, 0x40000000)
	return b
}

func appendBox(dst []byte, kind string, body func([]byte) []byte) []byte {
	at := len(dst)
	dst = append(dst, 0, 0, 0, 0)
	dst = append(dst, kind...)
	dst = body(dst)
	binary.BigEndian.PutUint32(dst[at:], uint32(len(dst)-at))
	return dst
}
