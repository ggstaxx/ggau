package ggau

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

// RecordSource says what a recording is of.
type RecordSource int

const (
	// Microphone is the sound that an input device hears.
	Microphone RecordSource = iota
	// Playback is all that an output device plays, this app's own sound
	// included, as when a screen is shared or recorded. It works on Windows,
	// and on Linux with PulseAudio or PipeWire; elsewhere Record fails with
	// ErrUnsupported. On Windows nothing comes while nothing plays. The
	// device's volume may count too, so that a muted one gives silence.
	Playback
)

// RecordConfig configures a recording.
type RecordConfig struct {
	Source RecordSource
	// Device is the ID of the microphone, or for Playback of the speaker. Empty
	// means the default one, which is followed when it changes.
	Device string
	// Format is what the Sink receives. A zero SampleRate means 48 kHz and
	// zero Channels means mono.
	Format Format
}

// RecordStats describes a recording.
type RecordStats struct {
	Format Format
	// Frames is the length at Format's rate. It includes all gaps but one at
	// the very end, whose Frame equals Frames.
	Frames int64
	Gaps   []Gap
}

// Duration is the length as time.
func (s RecordStats) Duration() time.Duration { return s.Format.Duration(s.Frames) }

// Gap is a stretch of audio that was lost because the Sink was too slow, the
// system skipped it, or the device was away.
type Gap struct {
	Frame  int64 // where it starts
	Frames int64
	Epoch  int // of the audio after it; see Block
}

// staleLevel is how long the level of a speaker holds when no audio comes.
const staleLevel = 200 * time.Millisecond

// Recorder is a recording in progress, of a microphone, a session or what a
// speaker plays.
type Recorder struct {
	eng   *Engine
	tap   *tap
	link  *link    // nil if it records a session
	call  *Session // nil if it has a microphone of its own
	loop  bool     // it records what a speaker plays
	level meter
	begun atomic.Bool // the sink was started
	born  time.Time
	heard atomic.Int64 // time.Since(born)+1 when audio last came; 0 before any audio

	mu     sync.Mutex
	gone   error // what ended it, other than the sink, Stop or Close
	closed bool
}

func newRecorder(e *Engine, sink Sink, f Format) *Recorder {
	r := &Recorder{eng: e, born: time.Now()}
	r.tap = newTap(sink, f, e.syncGate())
	r.tap.fail = func(err error) {
		e.events.emit(SinkFailed{Recorder: r, Err: err})
		r.halt() // no use keeping the microphone open
	}
	r.tap.ended = func() {
		r.halt()
		if r.call != nil {
			r.call.disownRec(r)
		}
		e.disown(r)
	}
	return r
}

// Record opens a microphone, or what c names, and writes to sink until Stop or Close. ctx only
// limits the opening, which can take long while the user is asked for
// permission. The sink is the recorder's from here on: it is closed exactly
// once, even if Record fails, and even without a Start if the device could not
// be opened. If the device is lost for good the recording ends as by Stop.
func (e *Engine) Record(ctx context.Context, sink Sink, c RecordConfig) (*Recorder, error) {
	f := c.Format
	if f.SampleRate == 0 {
		f.SampleRate = rate
	}
	if f.Channels == 0 {
		f.Channels = 1
	}
	if err := f.check(); err != nil {
		sink.Close()
		return nil, fmt.Errorf("record: %w", err)
	}
	if c.Source != Microphone && c.Source != Playback {
		sink.Close()
		return nil, fmt.Errorf("record: unknown source %d: %w", c.Source, ErrUnsupported)
	}
	r := newRecorder(e, sink, f)
	kind := driver.Input
	if r.loop = c.Source == Playback; r.loop {
		kind = driver.Output
	}
	r.link = newLink(e, r, []use{{kind: kind, id: c.Device}}, hooks{
		open: r.open, flow: r.flow, gone: r.finish,
	})
	err := e.own(r)
	if err == nil {
		err = r.link.connect(ctx)
	} else {
		r.link.abandon()
	}
	if err != nil {
		e.disown(r)
		r.tap.discard()
		if r.begun.CompareAndSwap(false, true) {
			sink.Close()
		} else {
			r.tap.leave()
		}
		return nil, fmt.Errorf("record: %w", err)
	}
	return r, nil
}

func (e *Engine) syncGate() *gate {
	if e.sync {
		return newGate()
	}
	return nil
}

func (r *Recorder) open(ctx context.Context, epoch int, uses []use, lost driver.LostFunc) (driver.Stream, error) {
	b, err := r.eng.backend()
	if err != nil {
		return nil, err
	}
	st, err := b.OpenInput(ctx, driver.InputConfig{
		DeviceID: uses[0].id,
		Loopback: r.loop,
		Channels: r.tap.out.Channels,
		OnLost:   lost,
		Capture:  func(c driver.Captured) { r.push(c, epoch) },
	})
	if err != nil {
		return nil, err
	}
	if err := r.begin(ctx); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// push is called from the driver's callback.
func (r *Recorder) push(c driver.Captured, epoch int) {
	if len(c.Samples) > 0 {
		if r.loop {
			now := time.Since(r.born)
			if h := r.heard.Load(); h != 0 && now-time.Duration(h-1) > staleLevel {
				r.level.reset()
			}
			r.level.add(c.Samples, r.tap.out.Channels)
			r.heard.Store(int64(now) + 1)
		} else {
			r.level.add(c.Samples, r.tap.out.Channels)
		}
	}
	r.tap.push(c, epoch)
}

// begin starts the sink, once there is a device.
func (r *Recorder) begin(ctx context.Context) error {
	if !r.begun.CompareAndSwap(false, true) {
		return nil
	}
	return r.tap.begin(ctx)
}

// begin starts the tap's goroutine and waits for the sink's Start.
func (t *tap) begin(ctx context.Context) error {
	started := make(chan error, 1)
	go t.run(started)
	select {
	case err := <-started:
		return err
	case <-ctx.Done():
		t.discard()
		return ctx.Err()
	}
}

func (r *Recorder) flow(on bool) {
	if !on {
		r.level.clear()
	}
}

// halt stops the flow of audio, maybe a little later.
func (r *Recorder) halt() {
	if r.link != nil {
		r.link.cancel()
	} else {
		r.call.remove(r)
	}
}

// finish ends the recording with what was captured, for the reason why.
func (r *Recorder) finish(why error) {
	r.mu.Lock()
	r.gone = why
	r.mu.Unlock()
	r.tap.finish()
}

// discard ends the recording without what was not written yet.
func (r *Recorder) discard() {
	r.mu.Lock()
	r.closed = r.closed || !isClosed(r.tap.done)
	r.mu.Unlock()
	r.tap.discard()
}

// Level is the loudness of what is being recorded.
func (r *Recorder) Level() Level {
	if isClosed(r.tap.done) {
		return Level{}
	}
	// On Windows nothing comes from a speaker while nothing plays.
	if r.loop {
		h := r.heard.Load()
		if h == 0 || time.Since(r.born)-time.Duration(h-1) > staleLevel {
			return Level{}
		}
	}
	return r.level.level()
}

// Stats describes the recording so far.
func (r *Recorder) Stats() RecordStats { return r.tap.snapshot() }

// Done is closed when the recording has ended, for whatever reason, and the
// sink is closed.
func (r *Recorder) Done() <-chan struct{} { return r.tap.done }

// Err tells why the recording ended: nil after Stop or the end of the session
// it recorded, ErrClosed if Close cut it short, the sink's error, or why the
// device stopped. It is nil until Done is closed.
func (r *Recorder) Err() error {
	if !isClosed(r.tap.done) {
		return nil
	}
	return r.outcome()
}

func (r *Recorder) outcome() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.tap.failure()
	if err == nil && r.closed {
		err = ErrClosed
	}
	if err == nil {
		err = r.gone
	}
	if err != nil {
		err = fmt.Errorf("record: %w", err)
	}
	return err
}

// Stop ends the recording, writes what is left and closes the sink. The stats
// are valid even with an error, which is that of Err. Stop waits for the sink
// as long as it takes, unless Close is called meanwhile.
func (r *Recorder) Stop() (RecordStats, error) {
	r.halt()
	if r.link != nil {
		<-r.link.done // the last audio is in
	}
	r.tap.finish()
	select {
	case <-r.tap.done:
	case <-r.tap.abort:
		r.tap.leave()
	}
	return r.tap.snapshot(), r.outcome()
}

// Close ends the recording and discards what was not written yet. The sink is
// still closed. Once the recording has ended it does nothing.
func (r *Recorder) Close() error {
	r.discard()
	r.halt()
	if r.link != nil {
		<-r.link.done
	}
	r.tap.leave()
	r.eng.disown(r)
	if err := r.tap.failure(); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return nil
}
