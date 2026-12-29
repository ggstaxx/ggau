package voice

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
)

// DefaultMaxDelay bounds the jitter buffer unless configured.
const DefaultMaxDelay = 400 * time.Millisecond

// ReceiverConfig configures a [Receiver]. The zero value is ready to use.
type ReceiverConfig struct {
	// MinDelay and MaxDelay bound the target delay, up to 500 ms. A MaxDelay
	// of 0 means DefaultMaxDelay. Packets later than MaxDelay are lost.
	// At most 64 packets are held, which limits the delay for packets shorter
	// than 10 ms.
	MinDelay, MaxDelay time.Duration
	// Channels is how many to play, 1 or 2, whatever the packets have. 0
	// means 1, and more than 2 mean 2.
	Channels int
}

// Stats describes a [Receiver] so far.
type Stats struct {
	Received  int64 // well-formed packets, including late and duplicate ones
	Lost      int64 // packets that never came
	Late      int64 // packets that came too late to play
	Duplicate int64
	Skipped   int64 // packets dropped to catch up after a stall
	Invalid   int64 // malformed packets
	Underruns int64 // times playback ran out of packets, also when the talker stopped

	Recovered int64 // lost packets of which the next one had a copy

	Concealed time.Duration // audio invented to cover for missing packets
	Delay     time.Duration // how long the fastest packets now wait to be played
	Target    time.Duration // the Delay that the current jitter calls for
	Drift     float64       // how much faster the sender's clock runs, such as 0.0001
}

const (
	slots = 64 // packets held, 1.28 s

	margin     = 5 * ms // delay beyond what the jitter calls for
	firstDelay = 40 * ms

	// Concealment starts to fade after fadeStart and is silent at fadeEnd.
	fadeStart = 40 * ms
	fadeEnd   = 120 * ms

	tooShort = 3 * ms // missing delay to add even in speech, less than margin

	noCopies = 500 // packets without a copy, after which none is expected

	tooLong = 200 * ms // excess delay to skip rather than play faster
	jumped  = sampleRate
)

type state uint8

const (
	missing state = iota
	held
	played
	late
)

type slot struct {
	seq     int64
	state   state
	ts      int64
	dur     int
	payload []byte
	copied  bool // it also has the audio before it
}

// Receiver plays the packets of one remote talker as 48 kHz audio. It
// implements [ggau.Source] and [ggau.Live], never ends, and is silent while
// the talker is. Its methods may be called from any goroutine.
type Receiver struct {
	mu    sync.Mutex
	dec   decoder
	ch    int
	rs    *mix.Resampler
	stats Stats

	minDelay, maxDelay float64 // frames, like all times here

	// Packets by sequence number. Those from head to last are still to play.
	slots      [slots]slot
	head, last int64
	first      int64
	lastTS     int64
	live       bool // a packet has come
	fresh      bool // nothing of this stream has been played
	probe      slot // a packet that does not fit the stream
	probeAt    float64
	oldAt      float64 // when old packets began to come and no others

	epoch  time.Time
	out    int64   // frames given to the reader
	block  float64 // recent size of one read
	media  extent  // arrival minus timestamp
	clock  extent  // arrival minus out
	jitter histogram
	drift  drift
	lossy  float64 // recent share of lost packets
	wait   float64 // how long to wait for a copy of a lost packet
	plain  int     // packets since the last one with a copy
	pull   float64 // drift given to the resampler

	seen    int64 // out at the last packet for which it had moved
	seenAt  float64
	stalled bool

	cursor    int64     // timestamp of the next frame to decode
	pcm       []float32 // decoded but not yet resampled
	mem       []float32
	tail      []float32 // audio to fade from into the next chunk
	tailed    bool
	switching bool // the stream was replaced
	run       int  // frames concealed in a row
	quiet     bool // concealment has faded out, or nothing has played
	pause     silence
	since     int // chunks since the delay was last changed
}

var (
	_ ggau.Source = (*Receiver)(nil)
	_ ggau.Live   = (*Receiver)(nil)
)

// NewReceiver returns a Receiver for one talker.
func NewReceiver(cfg ReceiverConfig) *Receiver {
	return newReceiver(cfg, newOpusDecoder(channels(cfg)))
}

func channels(cfg ReceiverConfig) int { return min(max(cfg.Channels, 1), 2) }

func newReceiver(cfg ReceiverConfig, dec decoder) *Receiver {
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = DefaultMaxDelay
	}
	most := min(cfg.MaxDelay.Seconds(), 0.5) * sampleRate
	ch := channels(cfg)
	return &Receiver{
		dec:      dec,
		ch:       ch,
		rs:       mix.NewResampler(ch, sampleRate, sampleRate),
		mem:      make([]float32, (frameSize+maxFrame+maxLag)*ch),
		tail:     make([]float32, overlap*ch),
		maxDelay: most,
		minDelay: min(max(cfg.MinDelay.Seconds(), 0)*sampleRate, most),
		media:    newExtent(4 * sampleRate),
		clock:    newExtent(1 * sampleRate),
		jitter:   newHistogram(firstDelay),
		quiet:    true,
		oldAt:    math.Inf(1),
	}
}

// Format implements [ggau.Source].
func (r *Receiver) Format() ggau.Format { return ggau.Format{SampleRate: sampleRate, Channels: r.ch} }

// MaxReadAhead implements [ggau.Live].
func (r *Receiver) MaxReadAhead() time.Duration { return 20 * time.Millisecond }

// Stats returns the current statistics.
func (r *Receiver) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats
	s.Drift = r.drift.est
	if r.live {
		s.Delay = duration(r.delay())
		s.Target = duration(r.target())
	}
	return s
}

// Reset clears buffered packets, timing estimates and statistics, as if the
// Receiver were new.
func (r *Receiver) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.slots {
		r.slots[i].state = missing
		r.slots[i].seq = 0
		r.slots[i].ts = 0
		r.slots[i].dur = 0
		r.slots[i].payload = r.slots[i].payload[:0]
	}
	r.stats = Stats{}
	r.head, r.last, r.first, r.lastTS = 0, 0, 0, 0
	r.live, r.fresh, r.switching = false, false, false
	r.probe = slot{}
	r.probeAt, r.oldAt = 0, math.Inf(1)
	r.epoch = time.Time{}
	r.out, r.block = 0, 0
	r.media.reset()
	r.clock.reset()
	r.jitter = newHistogram(firstDelay)
	r.drift = drift{}
	r.lossy, r.wait, r.plain = 0, 0, 0
	r.pull = 0
	r.rs.ResetDrift()
	r.rs.Reset()
	r.dec.reset()
	r.seen, r.seenAt, r.stalled = 0, 0, false
	r.cursor, r.pcm = 0, nil
	r.tailed, r.run, r.quiet = false, 0, true
	r.pause = silence{}
	r.since = 0
}

func duration(samples float64) time.Duration {
	return time.Duration(samples * float64(time.Second) / sampleRate)
}

// Push adds a packet that arrived at the given time, or now if that is zero.
// The times should come from one monotonic clock, such as [time.Now]. Push
// copies the payload.
func (r *Receiver) Push(p Packet, arrived time.Time) {
	if arrived.IsZero() {
		arrived = time.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	dur := 0
	if len(p.Payload) <= maxPayload {
		dur = r.dec.duration(p.Payload)
	}
	if dur == 0 {
		r.stats.Invalid++
		return
	}
	r.stats.Received++
	if r.epoch.IsZero() {
		r.epoch = arrived
	}
	at := arrived.Sub(r.epoch).Seconds() * sampleRate
	r.watch(at)
	if !r.live {
		r.begin(int64(p.Sequence), int64(p.Timestamp), at)
	}
	seq := r.last + int64(int16(p.Sequence-uint16(r.last)))
	ts := r.lastTS + int64(int32(p.Timestamp-uint32(r.lastTS)))

	if r.strange(seq, at-float64(ts)) {
		if r.old(seq, ts, at) {
			r.tooLate(seq)
			return
		}
		if r.probe.state != held || p.Sequence != uint16(r.probe.seq)+1 {
			// One stray packet must not disturb the stream. A second one that
			// follows it means that the stream has moved.
			r.probe.set(int64(p.Sequence), int64(p.Timestamp), dur, p.Payload)
			r.probeAt = at
			return
		}
		q := &r.probe
		q.state = missing
		r.begin(q.seq, q.ts, r.probeAt)
		r.accept(q.seq, q.ts, r.probeAt, at, q.dur, q.payload)
		seq, ts = q.seq+1, q.ts+int64(int32(p.Timestamp-uint32(q.ts)))
	}
	r.probe.state, r.oldAt = missing, math.Inf(1)
	r.accept(seq, ts, at, at, dur, p.Payload)
}

// strange reports whether a packet cannot belong to the current stream.
func (r *Receiver) strange(seq int64, media float64) bool {
	return seq <= r.last-slots || math.Abs(media-r.media.min()) > jumped
}

// old reports whether a strange packet is one of this stream that took very
// long. A sender that starts over at zero looks the same, but then nothing else
// comes, so the answer changes after 100 ms.
func (r *Receiver) old(seq, ts int64, at float64) bool {
	n, back := r.last-seq, r.lastTS-ts
	if n < 0 || back < n*minFrame || back > n*maxFrame {
		return false
	}
	r.oldAt = min(r.oldAt, at)
	return at-r.oldAt < 100*ms
}

// begin starts over with a new stream, whose first packet came at the given
// time.
func (r *Receiver) begin(seq, ts int64, at float64) {
	for i := range r.slots {
		r.slots[i].state = missing
		r.slots[i].seq = math.MinInt64
	}
	r.head, r.first, r.last, r.lastTS = seq, seq, seq-1, ts
	r.switching = r.live
	r.live, r.fresh = true, true
	r.lossy, r.wait, r.plain = 0, 0, 0
	r.anchor(ts, at)
}

// anchor takes the packet for one of the fastest, and plays it after the target
// delay. It must only be called while quiet or switching.
func (r *Receiver) anchor(ts int64, at float64) {
	r.media.reset()
	r.media.add(at, at-float64(ts))
	r.drift.jump()
	r.cursor = ts
	r.cursor += clampInt64(r.delay() - r.target())
}

func clampInt64(v float64) int64 {
	const limit = 1 << 62
	if math.IsNaN(v) {
		return 0
	}
	if v >= limit {
		return limit
	}
	if v <= -limit {
		return -limit
	}
	return int64(v)
}

func (r *Receiver) accept(seq, ts int64, at, now float64, dur int, payload []byte) {
	s := &r.slots[seq&(slots-1)]
	if s.seq == seq && s.state != missing {
		r.stats.Duplicate++
		return
	}
	end := ts + int64(dur)
	if r.quiet && !r.switching && seq > r.last && end <= r.cursor && r.next() == nil {
		// The talker paused without advancing the timestamp, or the network
		// stalled. Either way there is nothing left to be in time for.
		r.anchor(ts, at)
	}
	r.media.add(at, at-float64(ts))
	r.jitter.add(at-float64(ts)-r.media.min(), float64(dur)/frameSize)
	r.drift.add(now, at-float64(ts), now-float64(r.out), r.block)

	if seq < r.head {
		if !r.fresh || end <= r.cursor {
			r.tooLate(seq)
			return
		}
		r.head, r.first = seq, seq // reordered at the very start
	}
	full := false
	if head := seq - slots + 1; head > r.head {
		full = r.next() != nil
		r.pass(head)
	}
	if end <= r.cursor && !r.switching {
		// Concealment has already covered for it. Playing it anyway adds delay,
		// which is right only if there is too little.
		if r.delay()+float64(r.cursor-ts) > r.target() {
			r.last, r.lastTS = max(r.last, seq), max(r.lastTS, ts)
			r.tooLate(seq)
			return
		}
		r.cursor = ts
	}
	s.set(seq, ts, dur, payload)
	s.copied = r.dec.redundant(payload)
	r.last, r.lastTS = max(r.last, seq), max(r.lastTS, ts)
	if full { // nobody reads
		r.cursor = max(r.cursor, r.next().ts)
	}
}

// watch compares the reader's clock with ours whenever a packet comes, and
// starts over after the reader has been away.
func (r *Receiver) watch(now float64) {
	if now-r.seenAt-float64(r.out-r.seen) > 100*ms {
		r.stalled = true
	}
	if r.out != r.seen {
		if r.stalled {
			r.stalled = false
			r.clock.reset()
			r.drift.jump()
		}
		r.seen, r.seenAt = r.out, now
	}
	r.clock.add(now, now-float64(r.out))
}

func (s *slot) set(seq, ts int64, dur int, payload []byte) {
	s.seq, s.ts, s.dur, s.state = seq, ts, dur, held
	s.payload = append(s.payload[:0], payload...)
}

// tooLate counts a packet that cannot be played any more.
func (r *Receiver) tooLate(seq int64) {
	s := &r.slots[seq&(slots-1)]
	if s.seq == seq && s.state != missing {
		r.stats.Duplicate++
		return
	}
	r.stats.Late++
	if seq >= r.first && seq < r.head && r.stats.Lost > 0 {
		r.stats.Lost-- // it was given up on
	}
	if seq > s.seq || s.state == missing {
		s.seq, s.state = seq, late
	}
}

// pass gives up on the packets before head.
func (r *Receiver) pass(head int64) {
	for seq := r.head; seq < head; seq++ {
		s := &r.slots[seq&(slots-1)]
		switch {
		case s.seq != seq || s.state == missing:
			r.stats.Lost++
			r.count(true, nil)
		case s.state == held:
			r.stats.Skipped++
			s.state = played
		}
	}
	r.head = head
}

// next is the first packet still to play, or nil.
func (r *Receiver) next() *slot {
	for seq := r.head; seq <= r.last; seq++ {
		if s := &r.slots[seq&(slots-1)]; s.seq == seq && s.state == held {
			return s
		}
	}
	return nil
}

// delay is how long after its arrival the fastest packet would be played.
func (r *Receiver) delay() float64 {
	// A packet may arrive just before a read or just after it, which makes the
	// reader look up to one block slower or faster. Count on the worst.
	clock := min(r.clock.min(), r.clock.max()-r.block)
	if math.IsInf(clock, 0) {
		return r.target()
	}
	position := float64(r.cursor) - float64(len(r.pcm)/r.ch) - r.rs.Delay()
	return clock - r.media.min() + float64(r.out) - position
}

func (r *Receiver) target() float64 {
	return min(max(r.jitter.need()+margin+r.wait, r.minDelay), r.maxDelay)
}

// count notes whether a packet was lost. A copy of one comes with the packet
// after it, so if there are copies, and losses to use them for, that packet is
// waited for.
func (r *Receiver) count(lost bool, s *slot) {
	x := 0.0
	if lost {
		x = 1
	}
	r.lossy += (x - r.lossy) / 512
	r.plain++
	if s != nil && s.copied {
		r.plain = 0
	}
	switch {
	case r.lossy < 0.005, r.plain > noCopies:
		r.wait = 0
	case r.lossy > 0.01 && s != nil && s.copied:
		r.wait = float64(s.dur)
	}
}

// ReadFrames implements [ggau.Source]. It always fills dst.
func (r *Receiver) ReadFrames(_ context.Context, dst []float32) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	frames := len(dst) / r.ch
	if n := float64(frames); n > r.block {
		r.block = n
	} else {
		r.block += (n - r.block) / 64
	}
	for w := 0; w < frames; {
		if len(r.pcm) == 0 {
			r.pcm = r.step()
			r.follow(len(r.pcm) / r.ch)
		}
		n, used := r.rs.Process(dst[w*r.ch:frames*r.ch], r.pcm)
		r.pcm = r.pcm[used*r.ch:]
		r.out += int64(n)
		w += n
	}
	return frames, nil
}

// follow moves the resampler toward the estimated drift.
func (r *Receiver) follow(n int) {
	most := maxSlew * float64(n) / sampleRate
	if d := min(max(r.drift.est-r.pull, -most), most); d != 0 {
		r.pull += d
		r.rs.SetDrift(r.pull)
	}
}

// step returns the next chunk of audio, never empty.
func (r *Receiver) step() []float32 {
	if r.switching {
		r.switching = false
		if !r.quiet {
			x := r.conceal(frameSize)
			for i := range x {
				x[i] *= 1 - float32(i/r.ch)/frameSize
			}
			r.rest()
			r.dec.reset()
			r.cursor += frameSize
			return x
		}
		r.dec.reset()
	}
	s := r.next()
	if s == nil {
		if r.quiet {
			return r.idle(5*ms, 0, 0)
		}
		if r.run == 0 {
			r.stats.Underruns++
		}
		r.cursor += frameSize
		return r.conceal(frameSize)
	}
	extra := r.delay() - r.target()
	if wait := s.ts - r.cursor; wait > 0 {
		if s.copied && s.seq > r.head && wait >= int64(s.dur) {
			// The packet before it is lost, and a copy of that is here.
			if wait > int64(s.dur) {
				wait -= int64(s.dur)
			} else if x := r.recover(s); x != nil {
				return x
			}
		}
		if r.quiet {
			return r.idle(int(min(wait, 5*ms)), clampInt64(extra), wait)
		}
		n := min(wait, frameSize)
		r.cursor += n
		return r.conceal(int(n))
	}
	if extra > tooLong {
		if t := r.skipTo(r.cursor + clampInt64(extra)); t != s {
			s = t
			extra = r.delay() - r.target()
		}
	}
	return r.play(s, extra)
}

// recover returns the audio before a packet from the copy in it, or nil if that
// cannot be used.
func (r *Receiver) recover(s *slot) []float32 {
	x := r.mem[:s.dur*r.ch]
	if r.dec.recover(x, s.payload) != nil {
		return nil
	}
	bound(x)
	r.pass(s.seq) // if the packet itself still comes, it is late
	r.join(x)
	r.quiet, r.run = false, 0
	r.cursor = s.ts
	r.stats.Recovered++
	return x
}

// idle returns n frames of silence. As nobody can hear it, the delay may
// change freely, but not past what is to be heard next, most frames from here.
func (r *Receiver) idle(n int, extra, most int64) []float32 {
	x := r.mem[:n*r.ch]
	clear(x)
	move := int64(n)
	if extra > 0 {
		move += min(extra, most-move)
	} else {
		move = max(move+extra, 0)
	}
	r.cursor += move
	return x
}

// rest ends the current sound. The next packet starts from silence.
func (r *Receiver) rest() { r.quiet, r.run, r.tailed = true, 0, false }

// skipTo drops packets up to the given time, but never the last one.
func (r *Receiver) skipTo(ts int64) *slot {
	s := r.next()
	for s.ts+int64(s.dur) <= ts {
		s.state = missing
		t := r.next()
		s.state = held
		if t == nil {
			break
		}
		r.pass(t.seq)
		s = t
	}
	if s.ts > r.cursor {
		r.prepareTail()
		r.cursor = s.ts
	}
	return s
}

// prepareTail continues the current sound, to fade from it into what follows.
func (r *Receiver) prepareTail() {
	if r.quiet || r.tailed {
		return
	}
	x := r.mem[:frameSize*r.ch]
	if r.dec.conceal(x) == nil {
		copy(r.tail, x)
		r.tailed = true
	}
}

func (r *Receiver) play(s *slot, extra float64) []float32 {
	r.pass(s.seq)
	r.head, r.fresh = s.seq+1, false
	s.state = played
	n, err := r.dec.decode(r.mem[:maxFrame*r.ch], s.payload)
	if err != nil {
		r.count(false, nil) // a damaged one is no sign of copies
		r.stats.Invalid++
		r.cursor = s.ts + int64(s.dur)
		return r.conceal(min(s.dur, frameSize))
	}
	r.count(false, s)
	r.cursor = s.ts + int64(n)
	// Changing the delay takes 20 ms at once, so add short packets that follow.
	for n < frameSize {
		t := r.next()
		if t == nil || t.seq != r.head || t.ts != r.cursor {
			break
		}
		m, err := r.dec.decode(r.mem[n*r.ch:(n+maxFrame)*r.ch], t.payload)
		if err != nil {
			break // it fails again when its turn comes
		}
		r.head, t.state = t.seq+1, played
		r.count(false, t)
		r.cursor += int64(m)
		n += m
	}
	x := r.mem[:n*r.ch]
	r.join(x)
	r.quiet, r.run = false, 0
	return r.adjust(x, extra)
}

// join hides the seam before a decoded x.
func (r *Receiver) join(x []float32) {
	if r.tailed {
		r.blend(x)
		return
	}
	from := fade(r.run)
	if r.quiet {
		from = 0
	}
	if from < 1 {
		m := min(len(x), overlap*r.ch)
		for i := range m {
			x[i] *= from + (1-from)*float32(i/r.ch)/float32(m/r.ch)
		}
	}
}

// blend fades from the tail into x.
func (r *Receiver) blend(x []float32) {
	if !r.tailed {
		return
	}
	r.tailed = false
	m := min(len(x), overlap*r.ch)
	for i := range m {
		x[i] = r.tail[i] + (x[i]-r.tail[i])*float32(i/r.ch)/float32(m/r.ch)
	}
}

// fade is the gain after concealing the given number of frames.
func fade(run int) float32 {
	return min(max(1-float32(run-fadeStart)/(fadeEnd-fadeStart), 0), 1)
}

// conceal invents n frames, at most one packet.
func (r *Receiver) conceal(n int) []float32 {
	x := r.mem[:frameSize*r.ch]
	if r.quiet || r.run >= fadeEnd || r.dec.conceal(x) != nil {
		r.rest()
		clear(x[:n*r.ch])
		return x[:n*r.ch]
	}
	r.blend(x)
	for i := range x {
		x[i] *= fade(r.run + i/r.ch)
	}
	if n < frameSize {
		clear(r.tail)
		copy(r.tail, x[n*r.ch:])
		r.tailed = true
	}
	r.run += n
	r.stats.Concealed += duration(float64(n))
	return x[:n*r.ch]
}

// adjust moves the delay toward the target by leaving out or repeating a bit
// of x: anything in a pause, but only whole pitch periods in speech. Too little
// delay breaks up the sound, so it is allowed less than too much.
func (r *Receiver) adjust(x []float32, extra float64) []float32 {
	paused := r.pause.check(x)
	r.since++
	limit := min(len(x)/r.ch-overlap, maxLag)
	if limit < minLag {
		return x
	}
	switch {
	case paused && (extra < -tooShort || extra > 5*ms):
		lag := int(min(math.Abs(extra), float64(limit)))
		r.since = 0
		if extra > 0 {
			return shorten(x, lag, r.ch)
		}
		return lengthen(x, lag, r.ch)
	case paused:
	case extra < -tooShort && r.since >= 2:
		if lag, match := similar(x, limit, r.ch); match > 0.5 {
			r.since = 0
			return lengthen(x, lag, r.ch)
		}
	case extra > 20*ms && r.since >= 3 || extra > 60*ms:
		if lag, match := similar(x, limit, r.ch); match > 0.6 {
			r.since = 0
			return shorten(x, lag, r.ch)
		}
	}
	return x
}
