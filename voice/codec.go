package voice

import (
	"errors"

	"github.com/pion/opus"
)

const (
	// minFrame and maxFrame are the shortest and longest Opus packets, 2.5 and
	// 120 ms.
	minFrame = frameSize / 8
	maxFrame = 6 * frameSize
	// maxPayload is the largest packet accepted from the network.
	maxPayload = 4000
)

type encoder interface {
	// encode turns frameSize frames into one packet.
	encode(dst []byte, pcm []float32) (int, error)
	setBitrate(bps int) error
	// setLoss tells how many of 100 packets are lost.
	setLoss(percent int) error
}

type decoder interface {
	// duration is the packet's length in frames, or 0 if it is malformed.
	duration(payload []byte) int
	// decode returns how many frames it wrote.
	decode(dst []float32, payload []byte) (int, error)
	// conceal invents the frameSize frames that follow the last output.
	conceal(dst []float32) error
	// redundant reports whether a packet has a copy of the audio before it.
	redundant(payload []byte) bool
	// recover decodes the copy of the audio before a packet that is in the
	// packet, which is as long as the packet.
	recover(dst []float32, payload []byte) error
	reset()
}

type opusEncoder struct{ enc *opus.Encoder }

func newOpusEncoder(bitrate, channels int) (encoder, error) {
	enc, err := opus.NewEncoder(
		opus.WithBitrate(bitrate),
		opus.WithChannels(channels),
		opus.WithApplication(opus.ApplicationVoIP),
		opus.WithVBR(true),
	)
	return opusEncoder{enc}, err
}

func (e opusEncoder) encode(dst []byte, pcm []float32) (int, error) {
	return e.enc.EncodeFloat32(pcm, dst)
}

func (e opusEncoder) setBitrate(bps int) error  { return e.enc.SetBitrate(bps) }
func (e opusEncoder) setLoss(percent int) error { return e.enc.SetLossRate(percent) }

type opusDecoder struct {
	dec opus.Decoder
	ch  int
	pcm []int16
	// music tells that the last packet was one of CELT, after which the decoder
	// cannot use a copy. It would conceal without a word.
	music bool
}

var errNoCopy = errors.New("no copy to be used")

func newOpusDecoder(channels int) *opusDecoder {
	d := &opusDecoder{dec: opus.NewDecoder(), ch: channels, pcm: make([]int16, frameSize*channels)}
	d.reset()
	return d
}

func (d *opusDecoder) duration(p []byte) int { return opusDuration(p) }

func (d *opusDecoder) decode(dst []float32, p []byte) (int, error) {
	n, err := d.dec.DecodeToFloat32(p, dst)
	if err == nil && n <= 0 {
		err = errors.New("empty packet")
	}
	if err == nil {
		d.music = p[0]&0x80 != 0
	}
	if err == nil && !bound(dst[:n*d.ch]) {
		d.reset() // or it might never recover
	}
	return n, err
}

// bound limits x to [-1, 1], as a hostile packet can decode to anything, and
// reports whether all of it was finite.
func bound(x []float32) (finite bool) {
	finite = true
	for i, v := range x {
		if v >= -1 && v <= 1 {
			continue
		}
		if v-v != 0 { // NaN or infinite
			x[i], finite = 0, false
			continue
		}
		x[i] = min(max(v, -1), 1)
	}
	return finite
}

func (d *opusDecoder) conceal(dst []float32) error {
	if err := d.dec.DecodePLC(d.pcm); err != nil {
		return err
	}
	for i, v := range d.pcm {
		dst[i] = float32(v) / 32768
	}
	return nil
}

func (d *opusDecoder) redundant(p []byte) bool { return opusRedundant(p) }

func (d *opusDecoder) recover(dst []float32, p []byte) error {
	if d.music {
		return errNoCopy
	}
	pcm := d.pcm[:len(dst)]
	if err := d.dec.DecodeFEC(p, pcm); err != nil {
		return err
	}
	for i, v := range pcm {
		dst[i] = float32(v) / 32768
	}
	return nil
}

func (d *opusDecoder) reset() {
	// The arguments are constants the decoder supports.
	_ = d.dec.Init(sampleRate, d.ch)
	d.music = false
}

// opusRedundant reports whether a packet also has the audio before it, at a
// lower quality (RFC 6716, section 4.2.4). It only looks at packets of one
// frame of 10 or 20 ms, which calls use.
func opusRedundant(p []byte) bool {
	if len(p) < 3 {
		return false
	}
	switch c := p[0] >> 3; {
	case c >= 16, c < 12 && c&3 > 1: // CELT, or a longer frame
		return false
	}
	at, pad := 1, 0
	switch p[0] & 3 {
	case 1, 2:
		return false
	case 3: // it tells how many frames there are, and may be padded
		if p[1]&0x3f != 1 {
			return false
		}
		at = 2
		if p[1]&0x40 != 0 {
			for at < len(p) && p[at] == 255 {
				pad += 254
				at++
				if pad > len(p)-at {
					return false
				}
			}
			if at >= len(p) {
				return false
			}
			pad += int(p[at])
			at++
		}
	}
	if len(p)-at-pad < 2 {
		return false
	}
	// A flag for sound and one for the copy, for each channel.
	return p[at]&0x40 != 0 || p[0]&4 != 0 && p[at]&0x10 != 0
}

// opusDuration reads the length from the header (RFC 6716, section 3.1).
func opusDuration(p []byte) int {
	if len(p) == 0 {
		return 0
	}
	var size int
	switch c := int(p[0] >> 3); {
	case c < 12: // SILK
		size = [4]int{10, 20, 40, 60}[c&3] * ms
	case c < 16: // hybrid
		size = [2]int{10, 20}[c&1] * ms
	default: // CELT
		size = 120 << (c & 3)
	}
	count := 1
	switch p[0] & 3 {
	case 1, 2:
		count = 2
	case 3:
		if len(p) < 2 {
			return 0
		}
		count = int(p[1] & 0x3f)
	}
	if size *= count; size > maxFrame {
		return 0
	}
	return size
}
