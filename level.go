package ggau

import (
	"math"
	"sync/atomic"

	"github.com/ggstaxx/ggau/internal/mix"
)

// Level is the loudness of the latest 20 ms of audio, left and right. Both are
// equal for mono. Full scale is 1.
type Level struct {
	Peak, RMS [2]float32
}

const levelFrames = 960

// meter measures on the audio side and publishes to any reader.
type meter struct {
	frames int
	peak   [2]float32
	sum    [2]float64

	out [2]atomic.Uint64 // peak in the high half, RMS in the low half
}

func (m *meter) add(s []float32, channels int) {
	for len(s) > 0 {
		n := min(len(s), (levelFrames-m.frames)*channels)
		part := s[:n]
		if channels == 1 {
			minV, maxV, sumSq, valid := mix.StatsMono(part)
			if valid {
				absPeak := max(maxV, -minV)
				m.peak[0] = max(m.peak[0], absPeak)
				m.sum[0] += sumSq
			}
			m.frames += n
		} else {
			min0, max0, min1, max1, sumSq0, sumSq1, valid0, valid1 := mix.StatsStereo(part)
			if valid0 {
				absPeak := max(max0, -min0)
				m.peak[0] = max(m.peak[0], absPeak)
				m.sum[0] += sumSq0
			}
			if valid1 {
				absPeak := max(max1, -min1)
				m.peak[1] = max(m.peak[1], absPeak)
				m.sum[1] += sumSq1
			}
			m.frames += n / 2
		}
		s = s[n:]
		if m.frames < levelFrames {
			return
		}
		if channels == 1 {
			m.peak[1], m.sum[1] = m.peak[0], m.sum[0]
		}
		for c := range m.out {
			rms := float32(math.Sqrt(m.sum[c] / levelFrames))
			m.out[c].Store(uint64(math.Float32bits(m.peak[c]))<<32 | uint64(math.Float32bits(rms)))
		}
		m.frames, m.peak, m.sum = 0, [2]float32{}, [2]float64{}
	}
}

// clear shows silence while no audio flows.
func (m *meter) clear() {
	m.out[0].Store(0)
	m.out[1].Store(0)
}

// reset clears both the published level and any partial window being gathered.
// Call only from the audio callback that calls add.
func (m *meter) reset() {
	m.frames, m.peak, m.sum = 0, [2]float32{}, [2]float64{}
	m.clear()
}

func (m *meter) level() (l Level) {
	for c := range m.out {
		v := m.out[c].Load()
		l.Peak[c] = math.Float32frombits(uint32(v >> 32))
		l.RMS[c] = math.Float32frombits(uint32(v))
	}
	return l
}
