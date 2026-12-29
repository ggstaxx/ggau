package ggau

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

// EchoMode says how much a session depends on echo cancellation.
type EchoMode int

const (
	EchoPreferred EchoMode = iota // cancel echo if the system can
	EchoRequired                  // fail with ErrUnsupported if it cannot
	EchoOff
)

// EchoState says what the system does about echo.
type EchoState int

const (
	EchoUnknown     EchoState = iota // the system does not tell, or the session has ended
	EchoUnavailable                  // it cannot, with these devices
	EchoInactive                     // it could, but does not
	EchoActive                       // it says that it cancels echo; how well is not known
)

func (s EchoState) String() string {
	switch s {
	case EchoUnknown:
		return "unknown"
	case EchoUnavailable:
		return "unavailable"
	case EchoInactive:
		return "inactive"
	case EchoActive:
		return "active"
	default:
		return fmt.Sprintf("EchoState(%d)", s)
	}
}

// SessionConfig configures a call.
type SessionConfig struct {
	// Input and Output are device IDs. Empty means the default device, which
	// is followed when it changes.
	Input, Output string
	Echo          EchoMode
	// KeepProcs leaves GOMAXPROCS alone. By default the first open session
	// raises it by two and the last one restores it, because audio drops out
	// when goroutines keep every slot busy. A number that the app sets in
	// between is kept.
	KeepProcs bool
}

// SessionStats counts what went wrong in a session.
type SessionStats struct {
	Underruns int           // how often the speaker ran out of audio
	Silence   time.Duration // played because of that
	Buffer    time.Duration // audio kept ready for the speaker at the moment
	Lost      time.Duration // microphone audio that the system skipped
	Reopened  int           // how often the devices were opened again
}

// Session is a two-way stream for a call. Its output keeps running while
// nobody speaks.
type Session struct {
	eng   *Engine
	cfg   SessionConfig
	link  *link
	mixer *mixer
	lower func() // gives back GOMAXPROCS
	out   sessionOut

	inLevel meter
	muted   atomic.Bool
	mute    int // capture callback only: rampFrames is fully muted
	scratch [chunk]float32
	lost    atomic.Int64 // frames
	epochs  atomic.Int64
	echo    atomic.Int64

	mu      sync.Mutex
	duplex  driver.Duplex // link goroutine only writes
	polled  time.Time     // link goroutine only
	recs    cowSlice[*Recorder]
	owned   map[*Recorder]struct{} // recorders whose sinks have not finished closing yet
	why     error                  // what ended it, once something has
	quit    chan struct{}
	done    chan struct{}
	filling sync.Mutex    // held by the mixer goroutine while it adds to out
	mixing  chan struct{} // closed when the mixer goroutine is gone
	once    sync.Once
}

// OpenSession opens a microphone and a speaker together. It can take seconds.
// ctx only limits the opening.
func (e *Engine) OpenSession(ctx context.Context, c SessionConfig) (*Session, error) {
	s := &Session{
		eng: e, cfg: c, mixer: newMixer(e.sync), lower: func() {},
		quit: make(chan struct{}), done: make(chan struct{}), mixing: make(chan struct{}),
	}
	s.out.init()
	s.mixer.kick = func() { signal(s.mixer.fed) }
	s.mixer.fed = make(chan struct{}, 1)
	s.mixer.lag = s.lag
	s.link = newLink(e, s, []use{
		{kind: driver.Input, id: c.Input}, {kind: driver.Output, id: c.Output},
	}, hooks{open: s.open, tick: s.tick, flow: s.flow, gone: s.die})
	if !c.KeepProcs {
		s.lower = procs.raise()
	}
	if e.sync {
		close(s.mixing)
	} else {
		go s.mix()
	}
	err := e.own(s)
	if err == nil {
		err = s.link.connect(ctx)
	} else {
		s.link.abandon()
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("open session: %w", err)
	}
	return s, nil
}

func (s *Session) open(ctx context.Context, epoch int, uses []use, lost driver.LostFunc) (driver.Stream, error) {
	b, err := s.eng.backend()
	if err != nil {
		return nil, err
	}
	d, err := b.OpenDuplex(ctx, driver.DuplexConfig{
		InputID: uses[0].id, OutputID: uses[1].id, OutputChannels: 2,
		Echo:    driver.EchoMode(s.cfg.Echo),
		Render:  s.render,
		Capture: func(c driver.Captured) { s.capture(c, epoch) },
		OnLost:  lost,
	})
	if err != nil {
		return nil, err
	}
	state := d.Echo()
	if s.cfg.Echo == EchoRequired && state != driver.EchoOn {
		d.Close()
		return nil, fmt.Errorf("echo cancellation is %v: %w", EchoState(state), ErrUnsupported)
	}
	s.epochs.Store(int64(epoch))
	s.setEcho(EchoState(state), epoch > 0)
	return echoing{d, s}, nil
}

// echoing lets the link's goroutine ask the open stream about echo.
type echoing struct {
	driver.Duplex
	s *Session
}

func (e echoing) Start() error {
	e.s.duplex = e.Duplex
	return e.Duplex.Start()
}

func (s *Session) setEcho(e EchoState, tell bool) {
	if old := s.echo.Swap(int64(e)); tell && old != int64(e) {
		s.eng.events.emit(EchoChanged{Session: s, State: e})
	}
}

func (s *Session) flow(on bool) {
	if !on {
		s.duplex = nil
		s.inLevel.clear()
		for _, r := range s.recs.load() {
			r.level.clear()
		}
	}
	s.filling.Lock() // or old audio could follow after empty
	s.mixer.flow(on)
	if !on {
		s.out.empty()
	}
	s.filling.Unlock()
	signal(s.mixer.fed)
}

func (s *Session) tick() time.Duration {
	s.mixer.tick()
	if s.duplex != nil && time.Since(s.polled) > time.Second {
		s.polled = time.Now()
		s.setEcho(EchoState(s.duplex.Echo()), true)
	}
	return 20 * time.Millisecond
}

// lag is what waits in the ring and in the device.
func (s *Session) lag() (int64, bool) {
	if !s.mixer.flowing.Load() {
		return 0, true
	}
	d, ok := s.link.lag()
	return int64(s.out.ring.Len()/2) + toFrames(d), ok
}

// capture is the driver's callback for the microphone.
func (s *Session) capture(c driver.Captured, epoch int) {
	s.inLevel.add(c.Samples, 1)
	if c.Gap > 0 {
		s.lost.Add(c.Gap)
	}
	recs := s.recs.load()
	muted := s.muted.Load()
	if !muted && s.mute == 0 {
		for _, r := range recs {
			r.push(c, epoch)
		}
		return
	}
	for in := c.Samples; ; {
		n := min(len(in), len(s.scratch))
		out := s.scratch[:n]
		for i, v := range in[:n] {
			if muted && s.mute < rampFrames {
				s.mute++
			} else if !muted && s.mute > 0 {
				s.mute--
			}
			out[i] = v * float32(rampFrames-s.mute) / rampFrames
		}
		c.Samples = out
		for _, r := range recs {
			r.push(c, epoch)
		}
		if in = in[n:]; len(in) == 0 {
			return
		}
		c.Gap = 0
		if !c.Time.IsZero() {
			c.Time = c.Time.Add(toTime(int64(n)))
		}
	}
}

// Record writes the microphone to sink, as 48 kHz mono, until the recorder is
// stopped or the session ends. It is how a call gets its audio, and a session
// can have several recorders, which do not affect each other. ctx only limits
// the wait for the sink's Start. The sink is the recorder's from here on and
// closed exactly once, even if Record fails.
func (s *Session) Record(ctx context.Context, sink Sink) (*Recorder, error) {
	r := newRecorder(s.eng, sink, Format{SampleRate: rate, Channels: 1})
	r.call = s
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.link.ctx, cancel)()
	err := r.begin(ctx)
	if why := s.add(r, err == nil); why != nil {
		err = why
	}
	if err != nil {
		r.discard()
		r.tap.leave()
		return nil, fmt.Errorf("record: %w", err)
	}
	return r, nil
}

// add makes r receive audio if it started, unless the session has ended.
func (s *Session) add(r *Recorder, started bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.why == nil && started {
		s.recs.add(r)
		if s.owned == nil {
			s.owned = map[*Recorder]struct{}{}
		}
		s.owned[r] = struct{}{}
	}
	return s.why
}

func (s *Session) remove(r *Recorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs.remove(r)
}

func (s *Session) disownRec(r *Recorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.owned, r)
}

// NewPlayer returns a paused player on the session's output, whose sound the
// echo cancellation knows about.
func (s *Session) NewPlayer(src Source, opts ...PlayerOption) *Player {
	return newPlayer(s.mixer, src, opts)
}

// Input is the ID of the session's configured input device, or empty for the
// default microphone.
func (s *Session) Input() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Input
}

// Output is the ID of the session's configured output device, or empty for the
// default speaker.
func (s *Session) Output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Output
}

// SetDevices moves the session to another microphone and speaker in one reopen.
// Empty IDs mean the default devices. It does nothing after the session ends.
func (s *Session) SetDevices(input, output string) {
	s.mu.Lock()
	if s.why != nil || (s.cfg.Input == input && s.cfg.Output == output) {
		s.mu.Unlock()
		return
	}
	s.cfg.Input, s.cfg.Output = input, output
	s.mu.Unlock()
	s.link.retarget([]use{
		{kind: driver.Input, id: input}, {kind: driver.Output, id: output},
	})
	s.link.nudge()
}

// SetInput moves the session's microphone to another device; empty means the
// default microphone.
func (s *Session) SetInput(id string) {
	s.mu.Lock()
	out := s.cfg.Output
	if s.why != nil || s.cfg.Input == id {
		s.mu.Unlock()
		return
	}
	s.cfg.Input = id
	s.mu.Unlock()
	s.link.retarget([]use{
		{kind: driver.Input, id: id}, {kind: driver.Output, id: out},
	})
	s.link.nudge()
}

// SetOutput moves the session's speaker to another device; empty means the
// default speaker.
func (s *Session) SetOutput(id string) {
	s.mu.Lock()
	in := s.cfg.Input
	if s.why != nil || s.cfg.Output == id {
		s.mu.Unlock()
		return
	}
	s.cfg.Output = id
	s.mu.Unlock()
	s.link.retarget([]use{
		{kind: driver.Input, id: in}, {kind: driver.Output, id: id},
	})
	s.link.nudge()
}

// SetMuted replaces what recorders receive by silence. The microphone and echo
// cancellation keep running, and InputLevel still shows what they hear.
func (s *Session) SetMuted(m bool) { s.muted.Store(m) }

// Muted reports what SetMuted was told.
func (s *Session) Muted() bool { return s.muted.Load() }

// Echo is the state of echo cancellation. Changes are sent as EchoChanged.
func (s *Session) Echo() EchoState { return EchoState(s.echo.Load()) }

// InputLevel is the loudness of the microphone, muted or not.
func (s *Session) InputLevel() Level { return s.inLevel.level() }

// OutputLevel is the loudness of what the session plays.
func (s *Session) OutputLevel() Level { return s.mixer.level.level() }

// Stats counts since the session was opened.
func (s *Session) Stats() SessionStats {
	return SessionStats{
		Underruns: int(s.out.underruns.Load()),
		Silence:   toTime(s.out.silence.Load()),
		Buffer:    toTime(s.out.target.Load()),
		Lost:      toTime(s.lost.Load()),
		Reopened:  int(s.epochs.Load()),
	}
}

// Done is closed when the session has ended, by Close or because its devices
// are gone for good, and its players and recorders with it.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err tells why the session ended: ErrClosed if it was closed, or why the
// devices stopped. It is nil until Done is closed.
func (s *Session) Err() error {
	if !isClosed(s.done) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.why
}

// Close ends the session with its players and gives the sinks of recorders a
// moment to take what was captured before closing them.
func (s *Session) Close() error {
	s.end(ErrClosed)
	return nil
}

// die runs on the link's goroutine, which end waits for.
func (s *Session) die(err error) {
	err = fmt.Errorf("session: %w", err)
	s.settle(err)
	go s.end(err)
}

// settle fixes the reason for the end. From then on nothing can be added.
func (s *Session) settle(why error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.why == nil {
		s.why = why
	}
	return s.why
}

func (s *Session) end(why error) {
	s.once.Do(func() {
		why = s.settle(why)
		s.mu.Lock()
		recs := s.recs.swap(nil)
		var closing []*Recorder
		if len(s.owned) > 0 {
			closing = make([]*Recorder, 0, len(s.owned))
			for r := range s.owned {
				closing = append(closing, r)
			}
			clear(s.owned)
		}
		s.mu.Unlock()
		var gone error // closing the session is a normal end for a recorder
		if why != ErrClosed {
			gone = why
		}
		for _, r := range recs {
			r.finish(gone)
		}
		s.link.cancel()
		s.mixer.close(why)
		<-s.link.done
		close(s.quit)
		<-s.mixing
		for _, r := range closing {
			r.tap.leave()
			r.discard()
		}
		s.echo.Store(int64(EchoUnknown))
		s.lower()
		s.eng.disown(s)
		close(s.done)
	})
}
