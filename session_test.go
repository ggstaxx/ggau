package ggau_test

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/ggautest"
)

func session(t *testing.T, eng *ggau.Engine, c ggau.SessionConfig) *ggau.Session {
	t.Helper()
	c.KeepProcs = true
	s, err := eng.OpenSession(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSessionIsExact(t *testing.T) {
	w := ggautest.NewWorld()
	w.SetBlocks(480, 1023, 64)
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	a, b := &sink{}, &sink{}
	if _, err := call.Record(ctx, a); err != nil {
		t.Fatal(err)
	}
	in := count(1, 20000)
	w.Microphone("").Feed(in)
	p := call.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(5000)
	if _, err := call.Record(ctx, b); err != nil {
		t.Fatal(err)
	}
	w.AdvanceFrames(5000)
	same(t, "speaker", w.Speaker("").Take(), double(in[:10000]))
	if l := call.OutputLevel(); l.Peak[0] == 0 {
		t.Fatal("output level", l)
	}
	call.Close()
	call.Close()
	same(t, "first sink", a.samples, in[:10000])
	same(t, "second sink", b.samples, in[5000:10000])
	if b.blocks[0].Frame != 0 || a.closes != 1 || b.closes != 1 || a.format != mono {
		t.Fatal("sinks", b.blocks[0].Frame, a.closes, b.closes, a.format)
	}
	<-p.Done()
	if p.Err() != ggau.ErrClosed || w.Speaker("").Running() || w.Microphone("").Running() {
		t.Fatal("still open")
	}
	late := &sink{}
	if _, err := call.Record(ctx, late); !errors.Is(err, ggau.ErrClosed) || late.closes != 1 {
		t.Fatal(err, late.closes)
	}
}

func TestMute(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	s := &sink{}
	call.Record(ctx, s)
	w.Microphone("").Feed(constant(0.5, 10000))
	w.SetBlocks(1200)
	w.AdvanceFrames(1200)
	call.SetMuted(true)
	w.AdvanceFrames(1200)
	if l := call.InputLevel(); l.Peak[0] != 0.5 || !call.Muted() {
		t.Fatal("input level", l)
	}
	w.Microphone("").Lose(100)
	w.AdvanceFrames(1300)
	call.SetMuted(false)
	w.AdvanceFrames(1200)
	want := constant(0.5, 4800)
	clear(want[1200:3600])
	for i := range ramp {
		want[1200+i] = 0.5 * float32(ramp-1-i) / ramp
		want[3600+i] = 0.5 * float32(i+1) / ramp
	}
	same(t, "muted", s.samples, want)
	if gaps, _ := s.timeline(t); len(gaps) != 1 || gaps[0].Frames != 100 {
		t.Fatal(gaps)
	}
	if call.Stats().Lost != 100*time.Second/rate {
		t.Fatal(call.Stats())
	}
}

func TestEcho(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := log.of(w.Engine(ggau.Config{}))
		defer eng.Close()
		off := session(t, eng, ggau.SessionConfig{Echo: ggau.EchoOff})
		if off.Echo() != ggau.EchoInactive {
			t.Fatal(off.Echo())
		}
		off.Close()
		call := session(t, eng, ggau.SessionConfig{})
		if call.Echo() != ggau.EchoActive {
			t.Fatal(call.Echo())
		}
		w.SetEcho(ggau.EchoUnavailable)
		time.Sleep(2 * time.Second)
		if e := want[ggau.EchoChanged](t, log); e.Session != call || e.State != ggau.EchoUnavailable {
			t.Fatalf("%+v", e)
		}
		if _, err := eng.OpenSession(ctx, ggau.SessionConfig{Echo: ggau.EchoRequired, KeepProcs: true}); !errors.Is(err, ggau.ErrUnsupported) {
			t.Fatal(err)
		}
		// A session that needs echo cancellation ends when a new device has none.
		w.SetEcho(ggau.EchoActive)
		strict := session(t, eng, ggau.SessionConfig{Echo: ggau.EchoRequired})
		call.Close()
		w.SetEcho(ggau.EchoUnavailable)
		w.Break("speaker", errBroken)
		for {
			e := log.next(t)
			if e, ok := e.(ggau.StreamError); ok && !e.Retrying {
				if !errors.Is(e.Err, ggau.ErrUnsupported) || e.Origin != strict {
					t.Fatalf("%+v", e)
				}
				break
			}
		}
		if w.Microphone("").Running() {
			t.Fatal("still listening")
		}
	})
}

func TestSessionReopens(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddSpeaker("b")
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{}))
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	s := &sink{}
	call.Record(ctx, s)
	in := count(1, 20000)
	p := call.NewPlayer(clip(t, in, mono).Source())
	p.Play()
	w.AdvanceFrames(960)
	w.Remove("speaker")
	want[ggau.StreamError](t, log)
	if e := want[ggau.StreamReopened](t, log); e.Origin != call {
		t.Fatalf("%+v", e)
	}
	w.Speaker("").Take()
	w.AdvanceFrames(960)
	same(t, "after", left(w.Speaker("").Take())[ramp:], in[960+ramp:1920])
	if call.Stats().Reopened != 1 {
		t.Fatal(call.Stats())
	}
	call.Close()
	if last := s.blocks[len(s.blocks)-1]; last.Epoch != 1 || last.Gap != 0 || last.Frame != 1440 {
		t.Fatalf("last block %d, gap %d, epoch %d", last.Frame, last.Gap, last.Epoch)
	}

	named := session(t, eng, ggau.SessionConfig{Input: "microphone"})
	w.Remove("microphone")
	if e := want[ggau.DeviceLost](t, log); e.Origin != named || e.Device != "microphone" {
		t.Fatalf("%+v", e)
	}
	if w.Speaker("").Running() {
		t.Fatal("still running")
	}
}

func TestSessionSinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		log := newEventLog()
		eng := log.of(w.AsyncEngine(ggau.Config{}))
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		if _, err := call.Record(ctx, &sink{starting: func() error { return errBroken }}); !errors.Is(err, errBroken) {
			t.Fatal(err)
		}
		bad := &sink{before: func(b ggau.Block) error { return errBroken }}
		free := make(chan struct{})
		stuck := &sink{before: func(b ggau.Block) error { <-free; return nil }}
		good := &sink{}
		var recs []*ggau.Recorder
		for _, s := range []*sink{bad, stuck, good} {
			r, err := call.Record(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			recs = append(recs, r)
		}
		w.Run(3 * time.Second)
		if e := want[ggau.SinkFailed](t, log); e.Recorder != recs[0] || e.Err != errBroken {
			t.Fatalf("%+v", e)
		}
		begin := time.Now()
		call.Close()
		if d := time.Since(begin); d > 200*ms {
			t.Fatal("Close took", d)
		}
		if gaps, n := good.timeline(t); len(gaps) != 0 || n != 3*rate {
			t.Fatal("good sink got", n, gaps)
		}
		if isDone(recs[1].Done()) || !isDone(recs[2].Done()) || recs[2].Err() != nil {
			t.Fatal("after Close:", recs[1].Err(), recs[2].Err())
		}
		close(free)
		synctest.Wait()
		if bad.closes != 1 || stuck.closes != 1 || good.closes != 1 {
			t.Fatal(bad.closes, stuck.closes, good.closes)
		}
		if !errors.Is(recs[0].Err(), errBroken) || !errors.Is(recs[1].Err(), ggau.ErrClosed) {
			t.Fatal(recs[0].Err(), recs[1].Err())
		}
	})
}

// TestSessionMixer runs the real mixer goroutine in virtual time: no dropouts,
// little buffering, and it recovers from a hold-up.
func TestSessionMixer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		src := &live{ahead: 20 * ms}
		p := call.NewPlayer(src)
		p.Play()
		synctest.Wait()
		w.Run(200 * ms)
		w.Speaker("").Take()
		w.Run(2 * time.Second)
		out := left(w.Speaker("").Take())
		for i := 1; i < len(out); i++ {
			if d := (out[i] - out[i-1]) * (1 << 20); math.Abs(float64(d-1)) > 0.01 {
				t.Fatalf("frame %d is followed by %v", i, d)
			}
		}
		s := call.Stats()
		if s.Underruns != 0 || s.Silence != 0 || s.Buffer != 20*ms {
			t.Fatalf("%+v", s)
		}
		if ahead := float32(src.pos.Load()) - out[len(out)-1]*(1<<20); ahead > 2*960+480 {
			t.Fatalf("%v frames behind the source", ahead)
		}

		// The mixer sleeps through 60 ms of callbacks, twice.
		for range 2 {
			w.Advance(60 * ms)
			w.Run(100 * ms)
		}
		s = call.Stats()
		if s.Underruns < 2 || s.Silence < 40*ms || s.Buffer <= 20*ms || s.Buffer > 100*ms {
			t.Fatalf("%+v", s)
		}
		w.Speaker("").Take()
		w.Run(60 * time.Second)
		if after := call.Stats(); after.Underruns != s.Underruns || after.Buffer != 20*ms {
			t.Fatalf("%+v", after)
		}
	})
}

func TestStuckSourceInSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := ggautest.NewWorld()
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call := session(t, eng, ggau.SessionConfig{})
		src, entered, release := blocked()
		defer release()
		call.NewPlayer(src).Play()
		<-entered
		// This one stalls after it was heard.
		n := 0
		gone, _, let := blocked()
		defer let()
		call.NewPlayer(&source{f: mono, read: func(c context.Context, dst []float32) (int, error) {
			if n += len(dst); n > rate {
				return gone.read(c, dst)
			}
			return len(dst), nil
		}}).Play()
		p := call.NewPlayer(endless(0.5))
		p.Play()
		synctest.Wait()
		w.Run(100 * ms)
		w.Speaker("").Take()
		w.Run(2 * time.Second)
		if out := w.Speaker("").Take(); slices.Min(out) != 0.5 || call.Stats().Underruns != 0 {
			t.Fatal("dropouts:", slices.Min(out), call.Stats())
		}
		begin := time.Now()
		call.Close()
		if d := time.Since(begin); d > 200*ms {
			t.Fatal("Close took", d)
		}
	})
}

func TestSessionRaisesProcs(t *testing.T) {
	before := runtime.GOMAXPROCS(0)
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	open := func() *ggau.Session {
		s, err := eng.OpenSession(ctx, ggau.SessionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := open(), open()
	if n := runtime.GOMAXPROCS(0); n != before+2 {
		t.Fatal("two sessions:", n)
	}
	a.Close()
	if n := runtime.GOMAXPROCS(0); n != before+2 {
		t.Fatal("one session:", n)
	}
	b.Close()
	if n := runtime.GOMAXPROCS(0); n != before {
		t.Fatal("no session:", n)
	}
	w.FailOpens(errBroken)
	if _, err := eng.OpenSession(ctx, ggau.SessionConfig{}); !errors.Is(err, errBroken) || runtime.GOMAXPROCS(0) != before {
		t.Fatal(err, runtime.GOMAXPROCS(0))
	}
	s := session(t, eng, ggau.SessionConfig{}) // KeepProcs
	defer s.Close()
	if n := runtime.GOMAXPROCS(0); n != before {
		t.Fatal("KeepProcs:", n)
	}
}

// TestSessionEnds takes away the device of a call for good. Everything that
// belongs to the call ends with it and says why.
func TestSessionEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := runtime.GOMAXPROCS(0)
		w := ggautest.NewWorld()
		w.AddMicrophone("usb")
		eng := w.AsyncEngine(ggau.Config{})
		defer eng.Close()
		call, err := eng.OpenSession(ctx, ggau.SessionConfig{Input: "usb"})
		if err != nil {
			t.Fatal(err)
		}
		var late error // recording as soon as the news arrives
		eng.Subscribe(func(e ggau.Event) {
			if _, ok := e.(ggau.DeviceLost); ok {
				_, late = call.Record(ctx, &sink{})
			}
		})
		s := &sink{}
		r, err := call.Record(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		p, idle := call.NewPlayer(endless(0.5)), call.NewPlayer(endless(0.5))
		p.Play()
		w.Run(200 * ms)
		if isDone(call.Done()) || call.Err() != nil || isDone(r.Done()) || r.Err() != nil {
			t.Fatal("over too soon")
		}
		w.Remove("usb")
		<-call.Done()
		<-r.Done()
		<-p.Done()
		idle.Play()
		<-idle.Done()
		synctest.Wait()
		for what, err := range map[string]error{
			"session": call.Err(), "recorder": r.Err(), "player": p.Err(), "late player": idle.Err(), "late recorder": late,
		} {
			if !errors.Is(err, ggau.ErrNoDevice) {
				t.Errorf("%s: %v", what, err)
			}
		}
		if _, n := s.timeline(t); n != rate/5 || s.closes != 1 || call.Echo() != ggau.EchoUnknown {
			t.Fatal(n, s.closes, call.Echo())
		}
		if n := runtime.GOMAXPROCS(0); n != before {
			t.Fatal("GOMAXPROCS is still", n)
		}
		call.Close()
		if !errors.Is(call.Err(), ggau.ErrNoDevice) {
			t.Fatal("Close changed the reason:", call.Err())
		}
	})
}

// TestSessionRecorderStops ends one recording while the call goes on.
func TestSessionRecorderStops(t *testing.T) {
	w := ggautest.NewWorld()
	eng := w.Engine(ggau.Config{})
	defer eng.Close()
	call := session(t, eng, ggau.SessionConfig{})
	in := count(1, 4800)
	w.Microphone("").Feed(in)
	a, b := &sink{}, &sink{}
	r, err := call.Record(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	call.Record(ctx, b)
	w.AdvanceFrames(1920)
	if r.Level().Peak[0] == 0 {
		t.Fatal("no level")
	}
	stats, err := r.Stop()
	if err != nil || stats.Frames != 1920 || a.closes != 1 || !isDone(r.Done()) || r.Err() != nil {
		t.Fatal(stats, err, a.closes, r.Err())
	}
	w.AdvanceFrames(1920)
	call.Close()
	same(t, "stopped", a.samples, in[:1920])
	same(t, "the other", b.samples, in[:3840])
	if !errors.Is(call.Err(), ggau.ErrClosed) {
		t.Fatal(call.Err())
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	call = session(t, eng, ggau.SessionConfig{})
	free := make(chan struct{})
	defer close(free)
	if _, err := call.Record(canceled, &sink{starting: func() error { <-free; return nil }}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSessionSetDevices(t *testing.T) {
	w := ggautest.NewWorld()
	w.AddMicrophone("usb-mic")
	w.AddSpeaker("usb-spk")
	log := newEventLog()
	eng := log.of(w.Engine(ggau.Config{}))
	defer eng.Close()

	call := session(t, eng, ggau.SessionConfig{})
	defer call.Close()
	if call.Input() != "" || call.Output() != "" {
		t.Fatalf("initial devices %q %q", call.Input(), call.Output())
	}

	call.SetDevices("usb-mic", "usb-spk")
	if call.Input() != "usb-mic" || call.Output() != "usb-spk" {
		t.Fatalf("devices after SetDevices %q %q", call.Input(), call.Output())
	}
	if e := want[ggau.StreamReopened](t, log); e.Origin != call {
		t.Fatalf("%+v", e)
	}
	if !w.Microphone("usb-mic").Running() || !w.Speaker("usb-spk").Running() {
		t.Fatal("session did not move to new devices")
	}

	call.SetInput("")
	if call.Input() != "" || call.Output() != "usb-spk" {
		t.Fatalf("after SetInput %q %q", call.Input(), call.Output())
	}
	want[ggau.StreamReopened](t, log)
	if !w.Microphone("microphone").Running() || !w.Speaker("usb-spk").Running() {
		t.Fatal("session did not move input")
	}

	call.SetOutput("")
	if call.Input() != "" || call.Output() != "" {
		t.Fatalf("after SetOutput %q %q", call.Input(), call.Output())
	}
	want[ggau.StreamReopened](t, log)
	if !w.Speaker("speaker").Running() {
		t.Fatal("session did not move output")
	}
}

// TestSessionCloseWaitsForFailedRecorderSink ensures Session.Close and
// Engine.Close wait for a failed session recorder's sink to finish closing
// even though SinkFailed already detached the recorder from audio capture.
func TestSessionCloseWaitsForFailedRecorderSink(t *testing.T) {
	for _, viaEngine := range []bool{false, true} {
		name := "session_close"
		if viaEngine {
			name = "engine_close"
		}
		t.Run(name, func(t *testing.T) {
			w := ggautest.NewWorld()
			eng := w.Engine(ggau.Config{})
			defer eng.Close()
			call := session(t, eng, ggau.SessionConfig{})

			inClose := make(chan struct{})
			release := make(chan struct{})
			sk := &sink{
				before: func(ggau.Block) error { return errBroken },
				closing: func() error {
					close(inClose)
					<-release
					return nil
				},
			}
			r, err := call.Record(ctx, sk)
			if err != nil {
				t.Fatal(err)
			}

			w.Microphone("").Feed(constant(0.25, 480))
			w.AdvanceFrames(480)
			<-inClose // WriteBlock failed, r.halt() ran, sink.Close is in flight

			go func() {
				time.Sleep(15 * time.Millisecond)
				close(release)
			}()
			if viaEngine {
				if err := eng.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := call.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if got := sk.closed(); got != 1 {
				t.Fatalf("sink closed %d times after Close, want 1", got)
			}
			if !isDone(r.Done()) {
				t.Fatal("recorder Done not closed after Close")
			}
		})
	}
}
