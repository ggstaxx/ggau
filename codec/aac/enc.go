package aac

import (
	"encoding/binary"

	"github.com/ggstaxx/ggau"
)

// aacFrameSize is the number of PCM frames encoded into one AAC-LC access unit.
const aacFrameSize = 1024

// packetEncoder encodes interleaved float32 PCM into raw AAC-LC access units.
type packetEncoder interface {
	// config returns the AudioSpecificConfig bytes for the stream.
	config() []byte
	// bitrate returns the actual target bitrate in bits per second.
	bitrate() int
	// encode encodes interleaved float32 PCM (a multiple of the channel count)
	// and calls emit for each raw AAC-LC access unit produced. The slice passed
	// to emit is valid only until emit returns.
	encode(pcm []float32, emit func(unit []byte) error) error
	// flush drains any audio buffered inside the encoder and returns the
	// encoder's priming delay (leading) and trailing padding (trailing) in
	// frames. If the platform does not report trailing directly, it returns -1
	// and the caller computes it from the unit count and total input frames.
	flush(emit func(unit []byte) error) (leading, trailing int64, err error)
	// close releases any underlying native resources. Safe to call repeatedly.
	close()
}

// newEncoder opens the platform AAC-LC encoder. Overridden in tests.
var newEncoder = openPlatformEncoder

// adtsSampleRates maps standard AAC sample rates to their ISO 14496-3 frequency
// index (0..12).
var adtsSampleRates = [13]int{
	96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

func sampleRateIndex(rate int) int {
	for i, r := range adtsSampleRates {
		if r == rate {
			return i
		}
	}
	return -1
}

// defaultBitrate picks a reasonable AAC-LC bitrate for f when none was given.
func defaultBitrate(f ggau.Format) int {
	bps := 64000 * f.Channels
	if f.SampleRate <= 16000 {
		bps = 24000 * f.Channels
	} else if f.SampleRate <= 24000 {
		bps = 48000 * f.Channels
	}
	return bps
}

// makeAudioSpecificConfig builds a 2-byte (or 5-byte for explicit rates)
// ISO 14496-3 AudioSpecificConfig for AAC-LC (audioObjectType = 2).
func makeAudioSpecificConfig(rate, channels int) []byte {
	if idx := sampleRateIndex(rate); idx >= 0 {
		v := uint16(2)<<11 | uint16(idx)<<7 | uint16(channels)<<3
		return binary.BigEndian.AppendUint16(nil, v)
	}
	// audioObjectType(5)=2 | freqIdx(4)=15 | rate(24) | ch(4) | flags(3)=0 -> 40 bits
	v := uint64(2)<<35 | uint64(15)<<31 | uint64(rate&0xffffff)<<7 | uint64(channels&0xf)<<3
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	return append([]byte(nil), buf[3:8]...)
}
