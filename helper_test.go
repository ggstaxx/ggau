package ggau_test

import (
	"context"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
)

const (
	rate = ggautest.Rate
	ramp = 240 // frames
	ms   = time.Millisecond
)

var stereo = ggau.Format{SampleRate: rate, Channels: 2}
var mono = ggau.Format{SampleRate: rate, Channels: 1}

// count returns n mono samples that are all different, and can be told apart
// by eye: frame i is (first+i)/2^20.
func count(first, n int) []float32 {
	s := make([]float32, n)
	for i := range s {
		s[i] = float32(first+i) / (1 << 20)
	}
	return s
}

func constant(v float32, n int) []float32 { return slices.Repeat([]float32{v}, n) }

func double(mono []float32) []float32 {
	s := make([]float32, 0, 2*len(mono))
	for _, v := range mono {
		s = append(s, v, v)
	}
	return s
}

func clip(t testing.TB, samples []float32, f ggau.Format) *ggau.Clip {
	t.Helper()
	c, err := ggau.NewClip(samples, f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// left returns the left channel.
func left(s []float32) []float32 {
	l := make([]float32, len(s)/2)
	for i := range l {
		l[i] = s[2*i]
	}
	return l
}

func same(t *testing.T, what string, got, want []float32) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d samples, want %d", what, len(got), len(want))
	}
	for i := range got {
		if math.Abs(float64(got[i]-want[i])) > 1e-6 {
			t.Fatalf("%s: sample %d is %v, want %v", what, i, got[i], want[i])
		}
	}
}

// smooth fails if neighboring samples of either channel jump by more than
// limit.
func smooth(t *testing.T, s []float32, limit float32) {
	t.Helper()
	for i := 2; i < len(s); i++ {
		if d := s[i] - s[i-2]; d > limit || d < -limit {
			t.Fatalf("click of %v at frame %d", d, i/2)
		}
	}
}

func isDone(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// source is a scripted Source.
type source struct {
	f    ggau.Format
	read func(ctx context.Context, dst []float32) (int, error)
	seek func(frame int64) error
}

func (s *source) Format() ggau.Format { return s.f }
func (s *source) ReadFrames(ctx context.Context, dst []float32) (int, error) {
	return s.read(ctx, dst)
}

type seekable struct{ *source }

func (seekable) CanSeek() bool { return true }

func (s seekable) SeekFrame(_ context.Context, frame int64) error { return s.seek(frame) }

// endless plays a constant.
func endless(v float32) *source {
	return &source{f: mono, read: func(_ context.Context, dst []float32) (int, error) {
		for i := range dst {
			dst[i] = v
		}
		return len(dst), nil
	}}
}

// blocked ignores ctx and never returns before release.
func blocked() (s *source, entered chan struct{}, release func()) {
	entered = make(chan struct{})
	free := make(chan struct{})
	var once sync.Once
	return &source{f: mono, read: func(context.Context, []float32) (int, error) {
		once.Do(func() { close(entered) })
		<-free
		return 0, io.EOF
	}}, entered, sync.OnceFunc(func() { close(free) })
}

// live counts frames and never blocks.
type live struct {
	ahead time.Duration
	pos   atomic.Int64
}

func (l *live) Format() ggau.Format         { return mono }
func (l *live) MaxReadAhead() time.Duration { return l.ahead }
func (l *live) ReadFrames(_ context.Context, dst []float32) (int, error) {
	copy(dst, count(int(l.pos.Load()), len(dst)))
	l.pos.Add(int64(len(dst)))
	return len(dst), nil
}

// sink stores what it gets.
type sink struct {
	mu       sync.Mutex
	format   ggau.Format
	blocks   []ggau.Block
	samples  []float32
	starts   int
	closes   int
	before   func(ggau.Block) error // runs before a block is stored
	starting func() error
	closing  func() error
}

func (s *sink) Start(f ggau.Format) error {
	s.mu.Lock()
	s.format = f
	s.starts++
	s.mu.Unlock()
	if s.starting != nil {
		return s.starting()
	}
	return nil
}

func (s *sink) WriteBlock(b ggau.Block) error {
	if s.before != nil {
		if err := s.before(b); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samples = append(s.samples, b.Samples...)
	b.Samples = slices.Clone(b.Samples)
	s.blocks = append(s.blocks, b)
	return nil
}

func (s *sink) Close() error {
	var err error
	if s.closing != nil {
		err = s.closing()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	return err
}

func (s *sink) closed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

// timeline checks that blocks follow each other, gaps included, and returns
// their gaps.
func (s *sink) timeline(t *testing.T) (gaps []ggau.Gap, frames int64) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, b := range s.blocks {
		if b.Frame != frames+b.Gap {
			t.Fatalf("block %d is at %d with gap %d, but the one before ended at %d", i, b.Frame, b.Gap, frames)
		}
		if b.Gap > 0 {
			gaps = append(gaps, ggau.Gap{Frame: frames, Frames: b.Gap, Epoch: b.Epoch})
		}
		frames = b.Frame + int64(len(b.Samples)/s.format.Channels)
	}
	return gaps, frames
}

// recorder of events. next waits for one.
type eventLog chan ggau.Event

func newEventLog() eventLog { return make(chan ggau.Event, 1000) }

func (l eventLog) add(e ggau.Event) { l <- e }

// of subscribes to an engine and returns it.
func (l eventLog) of(e *ggau.Engine) *ggau.Engine {
	e.Subscribe(l.add)
	return e
}

// next skips DevicesChanged.
func (l eventLog) next(t *testing.T) ggau.Event {
	t.Helper()
	for {
		select {
		case e := <-l:
			if _, ok := e.(ggau.DevicesChanged); !ok {
				return e
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no event came")
		}
	}
}

func want[E ggau.Event](t *testing.T, l eventLog) E {
	t.Helper()
	e := l.next(t)
	got, ok := e.(E)
	if !ok {
		t.Fatalf("got event %T %+v, want %T", e, e, got)
	}
	return got
}
