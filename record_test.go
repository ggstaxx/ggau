package ggau_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
)

var ctx = context.Background()

func record(t *testing.T, eng *ggau.Engine, s ggau.Sink, c ggau.RecordConfig) *ggau.Recorder {
	t.Helper()
	r, err := eng.Record(ctx, s, c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRecordIsExact(t *testing.T) {
	for _, channels := range []int{1, 2} {
		w := ggautest.NewWorld()
		w.SetBlocks(480, 13, 5000)
		eng := w.Engine(ggau.Config{})
		mic := w.Microphone("")
		in := count(1, 100000)
		s := &sink{}
		r := record(t, eng, s, ggau.RecordConfig{Format: ggau.Format{Channels: channels}})
		start := w.Now()
		mic.Feed(in)
		w.AdvanceFrames(100000)
		if l := r.Level(); l.Peak[0] < 0.08 || l.Peak[0] != l.Peak[1] {
			t.Fatal("level", l)
		}
		stats, err := r.Stop()
		if err != nil || stats.Frames != 100000 || len(stats.Gaps) != 0 || stats.Format.Channels != channels {
			t.Fatal(stats, err)
		}
		if channels == 2 {
			in = double(in)
		}
		same(t, "recording", s.samples, in)
		s.timeline(t)
		for _, b := range s.blocks {
			if want := start.Add(time.Duration(b.Frame) * time.Second / rate); b.Time.Sub(want).Abs() > time.Microsecond {
				t.Fatalf("frame %d was captured at %v, want %v", b.Frame, b.Time, want)
			}
		}
		if s.starts != 1 || s.closes != 1 || mic.Running() {
			t.Fatal(s.starts, s.closes, mic.Running())
		}
		if again, err := r.Stop(); err != nil || again.Frames != stats.Frames {
			t.Fatal("second Stop:", again, err)
		}
		r.Close()
		eng.Close()
		if s.closes != 1 {
			t.Fatal("closed again")
		}
	}
}

func TestRecordGaps(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	mic := w.Microphone("")
	s := &sink{}
	r := record(t, eng, s, ggau.RecordConfig{})
	mic.Feed(count(1, 5000))
	w.AdvanceFrames(960)
	mic.Lose(600) // more than one callback
	w.AdvanceFrames(1440)
	stats, err := r.Stop()
	if err != nil || stats.Frames != 2400 {
		t.Fatal(stats, err)
	}
	gaps, _ := s.timeline(t)
	want := []ggau.Gap{{Frame: 960, Frames: 600}}
	if !slices.Equal(gaps, want) || !slices.Equal(stats.Gaps, want) {
		t.Fatal(gaps, stats.Gaps)
	}
	same(t, "around the gap", s.samples, append(count(1, 960), count(1561, 840)...))
}

func TestRecordResampled(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	mic := w.Microphone("")
	s := &sink{}
	r := record(t, eng, s, ggau.RecordConfig{Format: ggau.Format{SampleRate: 16000}})
	mic.Feed(constant(0.5, 96000))
	w.AdvanceFrames(48000)
	mic.Lose(4800)
	w.AdvanceFrames(48000)
	stats, err := r.Stop()
	if err != nil || stats.Frames < 31990 || stats.Frames > 32010 {
		t.Fatal(stats, err)
	}
	gaps, end := s.timeline(t)
	if len(gaps) != 1 || end != stats.Frames || s.format.SampleRate != 16000 {
		t.Fatal(gaps, end, s.format)
	}
	if g := gaps[0]; g.Frame+g.Frames != 17600 || g.Frames < 1590 || g.Frames > 1610 {
		t.Fatal(g)
	}
}

// TestRecordReopens moves the default microphone, and loses it for a while.
func TestRecordReopens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		w.AddMicrophone("b")
		log := newEventLog()
		eng := log.of(w.Engine(ggau.Config{}))
		defer eng.Close()
		s := &sink{}
		r := record(t, eng, s, ggau.RecordConfig{})
		w.AdvanceFrames(960)
		w.SetDefault("b")
		if e := want[ggau.StreamReopened](t, log); e.Origin != r {
			t.Fatalf("%+v", e)
		}
		w.AdvanceFrames(960)
		w.FailOpens(errBroken, errBroken, errBroken)
		w.Break("b", errBroken)
		want[ggau.StreamError](t, log)
		w.AdvanceFrames(4800) // nothing is recorded now
		time.Sleep(time.Second)
		want[ggau.StreamReopened](t, log)
		w.AdvanceFrames(960)
		stats, err := r.Stop()
		if err != nil || stats.Frames != 7680 {
			t.Fatal(stats, err)
		}
		gaps, _ := s.timeline(t)
		if want := []ggau.Gap{{Frame: 1920, Frames: 4800, Epoch: 2}}; !slices.Equal(gaps, want) || !slices.Equal(stats.Gaps, want) {
			t.Fatal(gaps, stats.Gaps)
		}
		for i, b := range s.blocks {
			if b.Epoch != i/2 {
				t.Fatalf("block %d has epoch %d", i, b.Epoch)
			}
		}
	})
}

func TestNamedMicrophoneVanishes(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddMicrophone("usb")
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{}))
	defer eng.Close()
	s := &sink{}
	r := record(t, eng, s, ggau.RecordConfig{Device: "usb"})
	w.AdvanceFrames(960)
	w.Remove("usb")
	if e := want[ggau.DeviceLost](t, log); e.Origin != r || e.Device != "usb" {
		t.Fatalf("%+v", e)
	}
	<-r.Done() // the sink is closed without Stop
	if !errors.Is(r.Err(), ggau.ErrNoDevice) || s.closes != 1 {
		t.Fatal(r.Err(), s.closes)
	}
	w.AdvanceFrames(960)
	stats, err := r.Stop()
	if !errors.Is(err, ggau.ErrNoDevice) || stats.Frames != 960 || s.closes != 1 {
		t.Fatal(stats, err, s.closes)
	}
}

func TestRecordErrors(t *testing.T) {
	w := ggautest.NewWorld()
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{}))
	defer eng.Close()
	try := func(s *sink, c ggau.RecordConfig, want error) {
		t.Helper()
		if _, err := eng.Record(ctx, s, c); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		if s.closes != 1 {
			t.Fatal("sink closed", s.closes, "times")
		}
		if m := w.Microphone(""); m != nil && m.Running() {
			t.Fatal("microphone still open")
		}
	}
	try(&sink{}, ggau.RecordConfig{Device: "none"}, ggau.ErrNoDevice)
	try(&sink{}, ggau.RecordConfig{Format: ggau.Format{Channels: 3}}, ggau.ErrFormat)
	try(&sink{starting: func() error { return errBroken }}, ggau.RecordConfig{}, errBroken)
	w.DenyMicrophone(true)
	try(&sink{}, ggau.RecordConfig{}, ggau.ErrPermission)
	if _, err := eng.Record(ctx, &sink{}, ggau.RecordConfig{}); errors.Is(err, ggau.ErrNoDevice) {
		t.Fatal("permission looks like a missing device:", err)
	}
	w.DenyMicrophone(false)
	w.Remove("microphone")
	try(&sink{}, ggau.RecordConfig{}, ggau.ErrNoDevice)

	// A sink that fails later stops the recording.
	w.AddMicrophone("new")
	n := 0
	s := &sink{before: func(ggau.Block) error {
		if n++; n == 3 {
			return errBroken
		}
		return nil
	}}
	r := record(t, eng, s, ggau.RecordConfig{})
	w.AdvanceFrames(5 * 480)
	if e := want[ggau.SinkFailed](t, log); e.Err != errBroken || e.Recorder != r {
		t.Fatalf("%+v", e)
	}
	stats, err := r.Stop()
	if !errors.Is(err, errBroken) || stats.Frames != 960 || s.closes != 1 {
		t.Fatal(stats, err, s.closes)
	}
}

// TestSlowSink checks that audio is lost, and counted, when the sink blocks for
// longer than the ring lasts.
func TestSlowSink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		once := false
		s := &sink{before: func(b ggau.Block) error {
			if !once && b.Frame >= rate/2 {
				once = true
				time.Sleep(3 * time.Second)
			}
			return nil
		}}
		r := record(t, eng, s, ggau.RecordConfig{})
		w.Microphone("").Feed(count(0, 6*rate))
		w.Run(5 * time.Second)
		stats, err := r.Stop()
		if err != nil || stats.Frames != 5*rate {
			t.Fatal(stats, err)
		}
		gaps, _ := s.timeline(t)
		if len(gaps) != 1 || !slices.Equal(gaps, stats.Gaps) || gaps[0].Frames < rate || gaps[0].Frames > 2*rate {
			t.Fatal(gaps, stats.Gaps)
		}
		for _, b := range s.blocks {
			same(t, "block", b.Samples, count(int(b.Frame), len(b.Samples)))
		}
	})
}

func TestStuckSink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		free := make(chan struct{})
		s := &sink{before: func(ggau.Block) error { <-free; return nil }}
		r := record(t, eng, s, ggau.RecordConfig{})
		w.Run(100 * ms)
		stopped := make(chan error)
		go func() {
			_, err := r.Stop()
			stopped <- err
		}()
		synctest.Wait()
		begin := time.Now()
		r.Close()
		if d := time.Since(begin); d > 200*ms {
			t.Fatal("Close took", d)
		}
		if err := <-stopped; !errors.Is(err, ggau.ErrClosed) {
			t.Fatal(err)
		}
		if w.Microphone("").Running() || s.closed() != 0 {
			t.Fatal("not stopped as it should be")
		}
		close(free)
		synctest.Wait()
		if s.closed() != 1 {
			t.Fatal("sink closed", s.closed(), "times")
		}

		// The same with a Start that hangs.
		free = make(chan struct{})
		s = &sink{starting: func() error { <-free; return nil }}
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := eng.Record(short, s, ggau.RecordConfig{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if s.closed() != 0 {
			t.Fatal("closed during Start")
		}
		close(free)
		synctest.Wait()
		if s.closed() != 1 {
			t.Fatal("sink closed", s.closed(), "times")
		}
	})
}

func TestCloseDiscards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		s := &sink{}
		r := record(t, eng, s, ggau.RecordConfig{})
		w.Run(100 * ms)
		eng.Close()
		if s.closed() != 1 || w.Microphone("").Running() {
			t.Fatal("engine left the recorder open")
		}
		if _, err := r.Stop(); !errors.Is(err, ggau.ErrClosed) {
			t.Fatal(err)
		}
	})
}

func TestTee(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	n := 0
	a := &sink{before: func(ggau.Block) error {
		if n++; n == 3 {
			return errBroken
		}
		return nil
	}}
	b := &sink{}
	r := record(t, eng, ggau.Tee(a, b), ggau.RecordConfig{})
	in := count(1, 4800)
	w.Microphone("").Feed(in)
	w.AdvanceFrames(5 * 480)
	<-r.Done()
	if !errors.Is(r.Err(), errBroken) || a.closes != 1 || b.closes != 1 {
		t.Fatal(r.Err(), a.closes, b.closes)
	}
	same(t, "the one that failed", a.samples, in[:960])
	same(t, "the other", b.samples, in[:1440])

	a, b = &sink{starting: func() error { return errBroken }}, &sink{}
	if _, err := eng.Record(ctx, ggau.Tee(a, b), ggau.RecordConfig{}); !errors.Is(err, errBroken) || a.closes != 1 || b.closes != 1 {
		t.Fatal(err, a.closes, b.closes)
	}
}

// Where a speaker that plays nothing gives nothing, the level is not to stay.
func TestPlaybackLevel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, source := range []ggau.RecordSource{ggau.Playback, ggau.Microphone} {
			w := ggautest.NewWorld()
			eng := w.Engine(ggau.Config{})
			r := record(t, eng, &sink{}, ggau.RecordConfig{Source: source})
			clip, err := ggau.NewClip(double(count(1, 5000)), ggau.Format{SampleRate: rate, Channels: 2})
			if err != nil {
				t.Fatal(err)
			}
			w.Microphone("").Feed(count(1, 5000))
			eng.Play(clip)
			w.AdvanceFrames(3000)
			if r.Level().Peak[0] == 0 {
				t.Errorf("source %d: no level", source)
			}
			time.Sleep(time.Second)
			if got := r.Level().Peak[0]; (got == 0) != (source == ggau.Playback) {
				t.Errorf("source %d: the level is %v a second later", source, got)
			}
			if err := eng.Close(); err != nil {
				t.Error(err)
			}
		}

		// After silence past staleLevel, resuming with a short quiet burst must
		// neither flash the old loud peak nor mix it into the partial window.
		w := ggautest.NewWorld()
		eng := w.Engine(ggau.Config{})
		r := record(t, eng, &sink{}, ggau.RecordConfig{Source: ggau.Playback})
		loud := clip(t, double(constant(0.9, 1400)), stereo)
		eng.Play(loud)
		w.AdvanceFrames(1400) // 1 published 960-frame window + 440 frames in partial window
		if got := r.Level().Peak[0]; got < 0.8 {
			t.Fatalf("loud peak = %v, want >= 0.8", got)
		}
		time.Sleep(time.Second)
		if got := r.Level().Peak[0]; got != 0 {
			t.Fatalf("peak after silence = %v, want 0", got)
		}
		quiet := clip(t, double(constant(0.05, 1400)), stereo)
		eng.Play(quiet)
		w.AdvanceFrames(480) // shorter than one 960-frame window
		if got := r.Level().Peak[0]; got > 0.1 {
			t.Fatalf("old peak flashed back on short quiet resume: %v", got)
		}
		w.AdvanceFrames(480) // completes the 960-frame window
		if got := r.Level().Peak[0]; got == 0 || got > 0.1 {
			t.Fatalf("resumed quiet peak = %v, want in (0, 0.1]", got)
		}
		if err := eng.Close(); err != nil {
			t.Error(err)
		}
	})
}

func TestRecordPlayback(t *testing.T) {
	for _, channels := range []int{1, 2} {
		w := ggautest.NewWorld()
		w.AddSpeaker("other")
		w.DenyMicrophone(true) // it needs none
		eng := w.Engine(ggau.Config{})
		s := &sink{}
		r := record(t, eng, s, ggau.RecordConfig{Source: ggau.Playback, Format: ggau.Format{Channels: channels}})
		w.AdvanceFrames(1000)
		clip, err := ggau.NewClip(double(count(1, 5000)), ggau.Format{SampleRate: rate, Channels: 2})
		if err != nil {
			t.Fatal(err)
		}
		eng.Play(clip)
		w.AdvanceFrames(9000)
		heard := w.Speaker("").Take()
		want := heard
		if channels == 1 {
			want = nil
			for i := 0; i < len(heard); i += 2 {
				want = append(want, (heard[i]+heard[i+1])/2)
			}
		}
		if len(s.samples) != 10000*channels || slices.Max(s.samples) == 0 {
			t.Fatalf("%d samples, the loudest %v", len(s.samples), slices.Max(s.samples))
		}
		same(t, "recording", s.samples, want)
		// It follows the default speaker.
		w.Advance(time.Second)
		w.SetDefault("other")
		w.Advance(time.Second)
		if w.Speaker("other").Opens() == 0 {
			t.Error("the recording stayed with the old speaker")
		}
		before := len(s.samples)
		eng.Play(clip)
		w.AdvanceFrames(9000)
		if got := s.samples[before:]; len(got) == 0 || slices.Max(got) == 0 {
			t.Errorf("%d samples from the new speaker, all silent", len(got))
		}
		if _, err := r.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	w := ggautest.NewWorld()
	s := &sink{}
	if _, err := w.Engine(ggau.Config{}).Record(ctx, s, ggau.RecordConfig{Source: 7}); !errors.Is(err, ggau.ErrUnsupported) || s.closes != 1 {
		t.Errorf("an unknown source: %v, the sink closed %d times", err, s.closes)
	}
	if _, err := w.Engine(ggau.Config{}).Record(ctx, &sink{}, ggau.RecordConfig{Source: ggau.Playback, Device: "mic"}); err == nil {
		t.Error("a microphone is taken for a speaker")
	}
}
