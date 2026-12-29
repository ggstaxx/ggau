package linuxaudio

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/jfreymuth/pulse/proto"
)

func equal(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestNoAudio(t *testing.T) {
	t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "none"))
	b := testBackend(t)
	ctx := context.Background()
	for _, kind := range []driver.Kind{driver.Output, driver.Input} {
		if list, err := b.Devices(ctx, kind); err != nil || len(list) != 0 {
			t.Errorf("devices %v, %v", list, err)
		}
	}
	_, err := b.OpenOutput(ctx, driver.OutputConfig{Channels: 2})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("output: %v", err)
	}
	_, err = b.OpenInput(ctx, driver.InputConfig{Channels: 1})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("input: %v", err)
	}
	_, err = b.OpenInput(ctx, driver.InputConfig{Channels: 1, Loopback: true})
	if !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("what is played: %v", err)
	}
	_, err = b.OpenDuplex(ctx, driver.DuplexConfig{OutputChannels: 1})
	if !errors.Is(err, driver.ErrNoDevice) {
		t.Errorf("duplex: %v", err)
	}
	_, err = b.Watch(func() {})
	if !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("watch: %v", err)
	}
	_, err = b.OpenOutput(ctx, driver.OutputConfig{Channels: 6})
	if !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("six channels: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.OpenOutput(canceled, driver.OutputConfig{Channels: 2}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
	check(t, b.Close())
	if _, err := b.OpenOutput(ctx, driver.OutputConfig{Channels: 2}); !errors.Is(err, driver.ErrClosed) {
		t.Errorf("closed: %v", err)
	}
}

func TestNew(t *testing.T) {
	t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "none"))
	b, err := New()
	check(t, err)
	check(t, b.Close())
}

func TestPulseServers(t *testing.T) {
	env := func(kv ...string) environ {
		m := make(map[string]string)
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return environ{get: func(k string) string { return m[k] }, uid: 1000, hostname: "box"}
	}
	equal(t, pulseServers(env()), []address{
		{"unix", "/run/user/1000/pulse/native"}, {"unix", "/run/pulse/native"},
	})
	equal(t, pulseServers(env("XDG_RUNTIME_DIR", "/x", "PULSE_RUNTIME_PATH", "/y")), []address{
		{"unix", "/y/native"}, {"unix", "/x/pulse/native"}, {"unix", "/run/pulse/native"},
	})
	equal(t, pulseServers(env("PULSE_SERVER", "{box}unix:/a {other}/b {box tcp:h:1 h tcp6:[::1] /d")), []address{
		{"unix", "/a"}, {"tcp", "h:1"}, {"tcp", "h:4713"}, {"tcp6", "[::1]:4713"}, {"unix", "/d"},
	})
}

func TestServerTraits(t *testing.T) {
	for _, c := range []struct {
		pkg, version, name string
		follows            bool
	}{
		{"pulseaudio", "16.1", "pulseaudio", true},
		{"pulseaudio", "13.99.1", "pulseaudio", true},
		{"pulseaudio", "13.0", "pulseaudio", false},
		{"pulseaudio", "11.1", "pulseaudio", false},
		{"PulseAudio (on PipeWire 0.3.65)", "15.0.0", "pipewire", true},
	} {
		name, follows := serverTraits(c.pkg, c.version)
		equal(t, name, c.name)
		equal(t, follows, c.follows)
	}
	equal(t, leftBehind(false, 1, 1, 2), true)
	equal(t, leftBehind(false, 2, 1, 2), false) // moved along
	equal(t, leftBehind(false, 3, 1, 2), false) // the user put it elsewhere
	equal(t, leftBehind(false, 1, 1, 1), false)
	equal(t, leftBehind(true, 1, 1, 2), false)
}

func TestEchoPairs(t *testing.T) {
	str := proto.PropListString
	sink := func(i uint32, name, drv string, module uint32, props proto.PropList) *proto.GetSinkInfoReply {
		return &proto.GetSinkInfoReply{SinkIndex: i, SinkName: name, Driver: drv, ModuleIndex: module, Properties: props}
	}
	source := func(i uint32, name, drv string, module, monitor uint32, props proto.PropList) *proto.GetSourceInfoReply {
		return &proto.GetSourceInfoReply{SourceIndex: i, SourceName: name, Driver: drv, ModuleIndex: module,
			MonitorSourceIndex: monitor, Properties: props}
	}
	const pa, none = "module-echo-cancel.c", proto.Undefined
	group := func(g string) proto.PropList { return proto.PropList{"node.link-group": str(g)} }
	masters := func(m string) proto.PropList { return proto.PropList{"device.master_device": str(m)} }
	sinks := []*proto.GetSinkInfoReply{
		sink(1, "hw", "module-alsa-card.c", 1, nil),
		sink(2, "hw.ec", pa, 7, masters("hw")),
		sink(3, "usb.ec", pa, 8, masters("usb")),
		sink(4, "debug.ec", pa, 9, masters("hw")),
		sink(5, "pw", "PipeWire", none, group("echo-cancel-1-2")),
		sink(6, "loop", "PipeWire", none, group("loopback-1-2")),
		sink(7, "half", pa, 10, nil),
	}
	sources := []*proto.GetSourceInfoReply{
		source(1, "mic", "module-alsa-card.c", 1, none, nil),
		source(2, "hw.ec.monitor", pa, 7, 2, nil),
		source(3, "mic.ec", pa, 7, none, masters("mic")),
		source(4, "usbmic.ec", pa, 8, none, masters("usbmic")),
		source(5, "debugmic.ec", pa, 9, none, masters("mic")),
		source(6, "pwmic", "PipeWire", none, none, group("echo-cancel-1-2")),
		source(7, "pw.monitor", "PipeWire", none, 5, group("echo-cancel-1-2")),
		source(8, "loopmic", "PipeWire", none, none, group("loopback-1-2")),
	}
	modules := []*proto.GetModuleInfoReply{{ModuleIndex: 9, ModuleArgs: "aec_method=null"}}
	pairs := findEchoPairs(sinks, sources, modules)
	var names []string
	for _, p := range pairs {
		names = append(names, p.sink+" "+p.source)
	}
	equal(t, names, []string{"hw.ec mic.ec", "usb.ec usbmic.ec", "pw pwmic"})

	choose := func(sink, source, defSink, defSource string) string {
		p, _ := choosePair(pairs, echoPair{}, sink, source, defaults{sink: defSink, source: defSource})
		return p.sink
	}
	equal(t, choose("", "", "usb", "usbmic"), "usb.ec")
	equal(t, choose("", "", "hw", "mic"), "hw.ec")
	equal(t, choose("", "", "pw", "pwmic"), "pw")
	equal(t, choose("", "pwmic", "hw", "mic"), "pw") // one side named
	equal(t, choose("hw", "", "hw", "mic"), "")      // named past the canceller
	equal(t, choose("hw.ec", "pwmic", "hw", "mic"), "")
	equal(t, choose("", "", "", ""), "hw.ec")
	equal(t, choose("", "", "hdmi", "mic"), "pw")                 // the others play elsewhere
	equal(t, choose("hw.ec", "", "hdmi", "mic"), "hw.ec")         // named
	equal(t, choose("hw.ec", "", "hdmi", "usbmic"), "")           // not the default microphone
	equal(t, choose("", "", "hw.ec", "mic.ec"), "hw.ec")          // the canceller is the default
	equal(t, choose("hw.ec", "mic.ec", "usb", "usbmic"), "hw.ec") // nothing left open

	// Configured targets are masters; those that do not exist are ignored.
	target := func(g, name string) proto.PropList {
		return proto.PropList{"node.link-group": str(g), "target.object": str(name)}
	}
	findMasters(pairs, sinks, sources,
		[]*proto.GetSinkInputInfoReply{{Properties: target("echo-cancel-1-2", "hw")}, {Properties: target("other", "loop")}},
		[]*proto.GetSourceOutputInfoReply{{Properties: target("echo-cancel-1-2", "gone")}, {}})
	equal(t, pairs[2].sinkMaster, "hw")
	equal(t, pairs[2].sourceMaster, "")
	equal(t, choose("", "", "hdmi", "mic"), "")

	// Among equals the one in use stays.
	same := []echoPair{{sink: "a", source: "a"}, {sink: "b", source: "b"}, {sink: "c", source: "c", sinkMaster: "hw"}}
	for def, want := range map[string]string{"hdmi": "b", "hw": "c"} {
		p, _ := choosePair(same, same[1], "", "", defaults{sink: def, source: "mic"})
		equal(t, p.sink, want)
	}
}

func TestDefaultsOr(t *testing.T) {
	old := defaults{sink: "a", source: "b", sinkIndex: 1, sourceIndex: 2, monitor: true}
	none := defaults{sinkIndex: proto.Undefined, sourceIndex: proto.Undefined}
	equal(t, none.or(old), old)
	next := defaults{sink: "c", source: "d", sinkIndex: 3, sourceIndex: 4}
	equal(t, next.or(old), next)
}

func TestCaptureClock(t *testing.T) {
	start := time.Unix(1000, 0)
	at := func(frame int64) time.Time { return start.Add(frameTime(frame)) }
	const block, late = 480, 20 * time.Millisecond

	// run delivers blocks of a device that lost some frames before one of them,
	// with a report every ten.
	run := func(c *captureClock, from, to, lost int64, inReply bool) (gap int64) {
		for f := from; f < to; f += block {
			now := at(f + lost + block).Add(late)
			g, first := c.next(block, now)
			gap += g
			if gap == lost {
				if d := first.Sub(at(f + lost)); d.Abs() > 25*time.Millisecond {
					t.Errorf("frame %d is off by %v", f, d)
				}
			}
			if f/block%10 == 0 {
				n := f + block
				if inReply {
					n += lost // the server counts what it skipped
				}
				c.report(now, late, n, n)
			}
		}
		return gap
	}
	for _, inReply := range []bool{false, true} {
		c := new(captureClock)
		equal(t, run(c, 0, 48000, 0, inReply), int64(0))
		gap := run(c, 48000, 96000, 4800, inReply)
		if d := gap - 4800; d < -200 || d > 200 {
			t.Errorf("gap %d", gap)
		}
	}

	c := new(captureClock)
	run(c, 0, 48000, 0, false)
	// One late report is no loss.
	c.report(at(48000).Add(late+200*time.Millisecond), late, 48000, 48000)
	c.report(at(48000).Add(late), late, 48000, 48000)
	c.report(at(48000).Add(late+200*time.Millisecond), late, 48000, 48000)
	equal(t, run(c, 48000, 52800, 0, false), int64(0))

	// After a known interruption one report is enough, once audio has come.
	c.interrupt()
	c.report(at(52800+24000).Add(late), late, 52800, 52800)
	if c.wantsReport() {
		t.Error("wants a report before there is audio")
	}
	now := at(52800 + 24000 + block).Add(late)
	c.next(block, now)
	if !c.wantsReport() {
		t.Error("wants no report")
	}
	c.report(now, late, 52800+block, 52800+block)
	gap, first := c.next(block, now.Add(10*time.Millisecond))
	if d := gap - 24000; d < -100 || d > 100 || c.wantsReport() {
		t.Errorf("gap %d", gap)
	}
	if d := first.Sub(at(52800 + 24000 + block)); d.Abs() > 3*time.Millisecond {
		t.Errorf("first frame off by %v", d)
	}
	// Audio that was only late is not lost.
	c.interrupt()
	now = now.Add(10*time.Millisecond + time.Second)
	c.next(2*block, now)
	c.report(now, late, 52800+2*block+48000, 52800+4*block)
	gap, _ = c.next(48000-2*block, now)
	equal(t, gap, int64(0))

	c.reset()
	gap, _ = c.next(block, at(1e6))
	equal(t, gap, int64(0))
}

func TestCaptureClockALSA(t *testing.T) {
	start := time.Unix(1000, 0)
	at := func(frame int64) time.Time { return start.Add(frameTime(frame)) }
	c := new(captureClock)
	for f := int64(0); f < 48000; f += 960 {
		c.track(at(f))
		gap, first := c.next(960, at(f+960))
		equal(t, gap, int64(0))
		equal(t, first, at(f))
	}
	c.track(at(48000 + 4800)) // late without an overrun
	gap, _ := c.next(960, at(48000+4800+960))
	equal(t, gap, int64(0))
	c.restart()
	c.track(at(1e5))
	gap, first := c.next(960, at(1e5+960))
	if gap < 1e5-48960-4800 || gap > 1e5-48960 || first.Sub(at(1e5)).Abs() > time.Millisecond {
		t.Errorf("gap %d, first %v", gap, first.Sub(start))
	}
}

func TestFrameTime(t *testing.T) {
	const year = 365 * 24 * 3600 * driver.SampleRate
	equal(t, timeFrames(frameTime(year+480)), int64(year+480))
	equal(t, frameTime(480), 10*time.Millisecond)
}

func TestThrottle(t *testing.T) {
	th := throttle{limit: 4800}
	th.reset()
	now := time.Unix(0, 0)
	moved := 0
	for now.Before(time.Unix(10, 0)) {
		if d := th.wait(480, now); d > 0 {
			now = now.Add(d + time.Microsecond)
			continue
		}
		th.take(480, now)
		moved += 480
	}
	if moved < 480000 || moved > 480000*1.03+4800 {
		t.Errorf("moved %d frames in 10 s", moved)
	}
}
