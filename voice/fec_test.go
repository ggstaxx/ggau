package voice

import (
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"
)

// redundant are packets of speech from libopus, most of which have a copy of
// the one before them.
func redundant(t testing.TB) (ps []Packet) {
	t.Helper()
	b, err := os.ReadFile("testdata/fec.pkt")
	if err != nil {
		t.Fatal(err)
	}
	for len(b) > 2 {
		n := 2 + int(binary.BigEndian.Uint16(b))
		ps = append(ps, Packet{Payload: b[2:n]})
		b = b[n:]
	}
	return ps
}

// far is the distance between the levels of two sounds in stretches of 5 ms,
// against the first one. It does not care about the phase, which a copy of
// lower quality does not keep.
func far(a, b []float32) float64 {
	var d, s float64
	for ; len(a) >= 240 && len(b) >= 240; a, b = a[240:], b[240:] {
		x, y := rms(a[:240]), rms(b[:240])
		d += (x - y) * (x - y)
		s += x * x
	}
	return math.Sqrt(d / s)
}

func TestRecover(t *testing.T) {
	ps := redundant(t)
	play := func(channels int, copies, lose bool) ([]float32, Stats) {
		r := NewReceiver(ReceiverConfig{MinDelay: 45 * time.Millisecond, Channels: channels})
		buf := make([]float32, frameSize/2*channels)
		var out []float32
		for i := range 2 * 600 {
			if k := i / 2; i%2 == 0 && !(lose && k > 100 && k%7 == 3) {
				p := ps[k%len(ps)]
				p.Sequence, p.Timestamp = uint16(k), uint32(k*frameSize)
				r.Push(p, time.Unix(0, int64(i)*10e6))
				if !copies {
					r.slots[k%slots].copied = false
				}
			}
			if _, err := r.ReadFrames(t.Context(), buf); err != nil {
				t.Fatal(err)
			}
			for j := 0; j < len(buf); j += channels {
				if buf[j] != buf[j+channels-1] {
					t.Fatal("the channels differ")
				}
				out = append(out, buf[j])
			}
		}
		return out[sampleRate*2:], r.Stats()
	}
	for _, ch := range []int{1, 2} {
		want, clean := play(ch, true, false)
		if clean.Recovered != 0 || clean.Lost != 0 {
			t.Fatalf("without losses: %+v", clean)
		}
		without, s := play(ch, false, true)
		with, f := play(ch, true, true)
		if s.Recovered != 0 || f.Recovered < f.Lost/3 || f.Concealed >= s.Concealed {
			t.Errorf("%d of %d recovered, %v invented, %v without copies", f.Recovered, f.Lost, f.Concealed, s.Concealed)
		}
		a, b := far(want, with), far(want, without)
		t.Logf("%d channels: %d of %d recovered, %.3f off, %.3f without copies", ch, f.Recovered, f.Lost, a, b)
		if a > 0.7*b {
			t.Errorf("%.3f off, %.3f without copies", a, b)
		}
	}
}

// Packets of a constant bitrate are padded, with a longer header.
func TestRecoverPadded(t *testing.T) {
	a, b := newOpusDecoder(1), newOpusDecoder(1)
	copies := 0
	x, y := make([]float32, frameSize), make([]float32, frameSize)
	for i, p := range redundant(t) {
		p := p.Payload
		for _, pad := range []int{-1, 0, 10, 254, 300} {
			q := []byte{p[0] | 3, 1}
			if pad >= 0 {
				q[1] |= 0x40
				n := pad
				for ; n >= 255; n -= 254 {
					q = append(q, 255)
				}
				q = append(q, byte(n))
			}
			q = append(q, p[1:]...)
			q = append(q, make([]byte, max(pad, 0))...)
			if opusRedundant(q) != opusRedundant(p) {
				t.Fatalf("packet %d with %d bytes of padding: %v, want %v", i, pad, opusRedundant(q), opusRedundant(p))
			}
			if pad == 300 && opusRedundant(p) {
				copies++
				if a.recover(x, p) != nil || b.recover(y, q) != nil || !slices.Equal(x, y) {
					t.Fatalf("packet %d: the copy differs when padded", i)
				}
			}
		}
	}
	if copies == 0 {
		t.Error("no copies")
	}
	for _, p := range [][]byte{
		{3, 0x41, 255},
		{3, 0x41, 255, 255},
		{3, 0x41, 5},
		{3, 0x41, 1, 0x40},
		{3, 0x41, 10, 0x40},
		{3, 0x41, 0, 0x40},
		{3, 0x01, 0x40},
		{3, 1},
		{3, 2, 0x40},
	} {
		if opusRedundant(p) {
			t.Errorf("%v has a copy", p)
		}
	}
}

type damagedCopying struct {
	copying
}

func (c *damagedCopying) decode(dst []float32, p []byte) (int, error) {
	if len(p) == 9 && p[8] == 0xff {
		return 0, errors.New("damaged packet")
	}
	return c.copying.decode(dst, p)
}

// Damaged packets whose header bits look like a copy must not grow the delay.
func TestDamagedPacketsDoNotGrowWait(t *testing.T) {
	c := &damagedCopying{copying: copying{size: frameSize}}
	r := newReceiver(ReceiverConfig{}, c)
	buf := make([]float32, frameSize/2)
	run := func(from, to int, corrupt bool) {
		for k := from; k < to; k++ {
			if !corrupt || k%10 != 3 {
				pkt := c.packet(k, k*frameSize, false)
				if corrupt && k%10 == 4 {
					pkt = c.packet(k, k*frameSize, true)
					pkt.Payload[8] = 0xff // redundant() == true, decode() fails
				}
				r.Push(pkt, time.Unix(0, int64(k)*20e6))
			}
			for range 2 {
				if _, err := r.ReadFrames(t.Context(), buf); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	run(0, 1000, false)
	before := r.Stats().Target
	run(1000, 3000, true)
	s := r.Stats()
	if s.Invalid == 0 {
		t.Fatal("expected invalid packets to be counted")
	}
	if s.Target-before > 5*time.Millisecond {
		t.Errorf("damaged packets grew target delay from %v to %v (invalid=%d)", before, s.Target, s.Invalid)
	}
}

// The delay only grows for copies if packets are lost and have them.
func TestWaitForCopies(t *testing.T) {
	ps := redundant(t)
	for name, tc := range map[string]struct {
		copies, lose bool
		wait         bool
	}{
		"no losses": {true, false, false},
		"no copies": {false, true, false},
		"both":      {true, true, true},
	} {
		in := ps
		if !tc.copies {
			in = opusPackets(t, speech(3*sampleRate), 0)
		}
		r := NewReceiver(ReceiverConfig{})
		buf := make([]float32, frameSize/2)
		run := func(from, to int, lose bool) {
			for k := from; k < to; k++ {
				if !lose || k%10 != 3 {
					p := in[k%len(in)]
					p.Sequence, p.Timestamp = uint16(k), uint32(k*frameSize)
					r.Push(p, time.Unix(0, int64(k)*20e6))
				}
				for range 2 {
					if _, err := r.ReadFrames(t.Context(), buf); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		run(0, 1000, false)
		before := r.Stats().Target
		run(1000, 3000, tc.lose)
		s := r.Stats()
		if grown := s.Target-before > 15*time.Millisecond; grown != tc.wait || (s.Recovered > 40) != tc.wait {
			t.Errorf("%s: the target went from %v to %v, %d of %d recovered", name, before, s.Target, s.Recovered, s.Lost)
		}
		run(3000, 5000, false)
		if s := r.Stats(); s.Target-before > 5*time.Millisecond {
			t.Errorf("%s: the target stays at %v after the losses", name, s.Target)
		}
	}
}

// copying is a codec whose packets have a copy of the audio before them unless
// they say no. It notes the positions of what it plays.
type copying struct {
	fakeCodec
	size   int
	played []int64
}

func (c *copying) packet(seq, ts int, copied bool) Packet {
	p := fakePayload(int64(ts), true)
	if !copied {
		p = append(p, 0)
	}
	return Packet{uint16(seq), uint32(ts), p}
}

func (c *copying) duration([]byte) int { return c.size }

func (c *copying) redundant(p []byte) bool { return len(p) == 9 }

func (c *copying) tone(dst []float32, at int64) {
	c.played = append(c.played, at)
	for i := range c.size {
		dst[i] = tone[(at+int64(i))%int64(len(tone))]
	}
	c.pos, c.loud = at+int64(c.size), true
}

func (c *copying) decode(dst []float32, p []byte) (int, error) {
	c.tone(dst, int64(binary.LittleEndian.Uint64(p)))
	return c.size, nil
}

func (c *copying) recover(dst []float32, p []byte) error {
	c.tone(dst, int64(binary.LittleEndian.Uint64(p))-int64(c.size))
	return nil
}

func TestCopies(t *testing.T) {
	const ms20 = 20 * time.Millisecond
	// Each case tells of the packets which are lost, how much later than the
	// packet before one starts besides its length, and whether it has a copy.
	for name, tc := range map[string]struct {
		size  int
		lost  func(k int) bool
		pause func(k int) int
		all   bool // whether each loss can be made up for
	}{
		"one":           {frameSize, func(k int) bool { return k%10 == 3 }, nil, true},
		"after a pause": {frameSize, func(k int) bool { return k%40 == 0 }, func(k int) int { return max(0, 1-k%40) * 20 * frameSize }, true},
		"two":           {frameSize, func(k int) bool { return k%11 < 2 }, nil, false},
		"two short":     {frameSize / 2, func(k int) bool { return k%11 < 2 }, nil, false},
		"no loss, but the time skips": {frameSize, func(int) bool { return false }, func(k int) int {
			return max(0, 1-k%8) * frameSize
		}, true},
	} {
		c := &copying{size: tc.size}
		r := newReceiver(ReceiverConfig{MinDelay: 60 * time.Millisecond}, c)
		buf := make([]float32, frameSize/2)
		ts, now := 0, 0
		lost := 0
		for k := range 3000 {
			if tc.pause != nil && k > 0 {
				ts += tc.pause(k)
			}
			for ; now < ts; now += len(buf) {
				if _, err := r.ReadFrames(t.Context(), buf); err != nil {
					t.Fatal(err)
				}
			}
			if k > 0 && tc.lost(k) {
				lost++
			} else {
				r.Push(c.packet(k, ts, true), time.Unix(0, int64(ts)*int64(ms20)/frameSize))
			}
			ts += tc.size
		}
		s := r.Stats()
		want := lost
		if !tc.all {
			want = lost / 2
		}
		if s.Recovered < int64(want)-2 || s.Recovered > int64(want)+1 || s.Lost < int64(lost)-2 || s.Lost > int64(lost) {
			t.Errorf("%s: %d lost, %d of them made up for, want %d and %d", name, s.Lost, s.Recovered, lost, want)
		}
		seen := map[int64]bool{}
		for _, at := range c.played {
			if seen[at] {
				t.Errorf("%s: %d was played twice", name, at)
				break
			}
			seen[at] = true
		}
	}
}

// A packet that comes after its copy was played is late.
func TestLateAfterCopy(t *testing.T) {
	c := &copying{size: frameSize}
	r := newReceiver(ReceiverConfig{}, c)
	buf := make([]float32, frameSize)
	push := func(k, at int) { r.Push(c.packet(k, k*frameSize, true), time.Unix(0, int64(at)*20e6)) }
	for k := range 200 {
		if k != 150 {
			push(k, k)
		}
		if r.stats.Recovered == 1 && r.minDelay == 0 {
			r.minDelay = 100 * ms // there is too little delay
			push(150, k)
		}
		if _, err := r.ReadFrames(t.Context(), buf); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	for _, at := range c.played {
		if at == 150*frameSize {
			n++
		}
	}
	if s := r.Stats(); n != 1 || s.Recovered != 1 || s.Late != 1 {
		t.Errorf("played %d times, %+v", n, s)
	}
}

// The delay for copies goes when there are none any more, though packets are
// still lost, and it does not come for a loss now and then.
func TestWaitEnds(t *testing.T) {
	for _, size := range []int{frameSize, frameSize / 2} {
		c := &copying{size: size}
		r := newReceiver(ReceiverConfig{}, c)
		buf := make([]float32, size)
		random := rand.New(rand.NewPCG(1, 2))
		ts, longer := 0, 0
		run := func(n int, loss float64, copied bool) {
			longer = 0
			for range n {
				if random.Float64() >= loss {
					r.Push(c.packet(ts/size, ts, copied), time.Unix(0, int64(ts)*20e6/frameSize))
				}
				ts += size
				if _, err := r.ReadFrames(t.Context(), buf); err != nil {
					t.Fatal(err)
				}
				if r.wait > 0 {
					longer++
				}
			}
		}
		if run(20000, 0.004, true); longer > 2000 {
			t.Errorf("%d: with few losses, the delay was longer for %d of 20000 packets", size, longer)
		}
		if run(3000, 0.05, true); longer < 2000 {
			t.Errorf("%d: with losses, the delay was longer only for %d of 3000 packets", size, longer)
		}
		if run(3000, 0.05, false); longer > 1000 || r.wait != 0 {
			t.Errorf("%d: without copies, the delay was longer for %d of 3000 packets", size, longer)
		}
	}
}

// Speech after music has a copy that the decoder cannot use.
func TestCopyAfterMusic(t *testing.T) {
	music, voice := opusPackets(t, speech(sampleRate), 64000), redundant(t)
	i := 0
	for i < len(voice) && !opusRedundant(voice[i].Payload) {
		i++
	}
	r := NewReceiver(ReceiverConfig{MinDelay: 45 * time.Millisecond})
	buf := make([]float32, frameSize)
	for k := range 60 {
		p := music[k%len(music)]
		if k > 50 {
			p = voice[i]
		}
		p.Sequence, p.Timestamp = uint16(k), uint32(k*frameSize)
		if k != 50 {
			r.Push(p, time.Unix(0, int64(k)*20e6))
		}
		if _, err := r.ReadFrames(t.Context(), buf); err != nil {
			t.Fatal(err)
		}
	}
	if s := r.Stats(); s.Lost != 1 || s.Recovered != 0 || s.Concealed == 0 {
		t.Errorf("%+v", s)
	}
}
