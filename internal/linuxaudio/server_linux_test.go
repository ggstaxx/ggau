package linuxaudio

import (
	"context"
	"errors"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

// These tests run against real sound servers that they start themselves with
// virtual devices, in a private runtime directory. GGAU_PULSE_TEST selects
// "pulseaudio" or "pipewire"; see testdata/pulse-test.sh.

const testRate = driver.SampleRate

type server struct {
	t     *testing.T
	kind  string
	procs []*exec.Cmd
	extra []string // pactl load-module arguments, repeated after a restart
}

func startServer(t *testing.T, modules ...string) *server {
	t.Helper()
	kind := os.Getenv("GGAU_PULSE_TEST")
	if kind != "pulseaudio" && kind != "pipewire" {
		t.Skip("GGAU_PULSE_TEST is not set")
	}
	dir, err := os.MkdirTemp("", "ggau")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	// These would lead to the servers of the session the tests run in.
	for _, name := range []string{"PULSE_SERVER", "PULSE_RUNTIME_PATH", "PULSE_COOKIE", "PIPEWIRE_REMOTE", "PIPEWIRE_RUNTIME_DIR", "PIPEWIRE_CORE", "WIREPLUMBER_CONFIG_DIR"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	conf := filepath.Join(dir, "config/wireplumber/wireplumber.conf.d")
	if err := os.MkdirAll(conf, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "ggau.conf"), []byte(noHardware), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, kind: kind, extra: modules}
	t.Cleanup(s.kill)
	s.start()
	return s
}

// noHardware keeps WirePlumber 0.5 and later off this machine's own devices,
// which the tests would find beside the virtual ones.
const noHardware = `
wireplumber.profiles = {
  main = {
    hardware.audio = disabled
    hardware.bluetooth = disabled
    hardware.video-capture = disabled
  }
}
`

const nullArgs = " rate=48000 channels=2"

func (s *server) start() {
	s.t.Helper()
	if s.kind == "pulseaudio" {
		s.spawn("pulseaudio", "-n", "--daemonize=no", "--exit-idle-time=-1", "--use-pid-file=no",
			"--disable-shm=yes", "-L", "module-native-protocol-unix")
	} else {
		s.spawn("pipewire")
		s.listens("pipewire-0") // the other two quit if they cannot connect
		s.spawn("wireplumber")
		s.spawn("pipewire-pulse")
	}
	s.listens("pulse/native")
	s.load("module-null-sink sink_name=out" + nullArgs)
	s.load("module-null-sink sink_name=other" + nullArgs)
	s.load("module-null-sink sink_name=mic" + nullArgs)
	s.load("module-remap-source source_name=vmic master=mic.monitor rate=48000 channels=2")
	if s.kind == "pulseaudio" {
		// Before version 14 this is what moves streams off a removed device.
		s.load("module-rescue-streams")
	}
	for _, m := range s.extra {
		s.load(m)
	}
	s.eventually("the devices", func() bool {
		sinks, _ := s.try("list", "short", "sinks")
		sources, _ := s.try("list", "short", "sources")
		return strings.Contains(sinks, "\tother\t") && strings.Contains(sources, "\tvmic\t")
	})
	s.eventually("the defaults", func() bool {
		// PipeWire refuses until its session manager is up.
		s.try("set-default-sink", "out")
		s.try("set-default-source", "vmic")
		info, _ := s.try("info")
		return strings.Contains(info, "Default Sink: out\n") && strings.Contains(info, "Default Source: vmic\n")
	})
}

// listens waits for a server to accept connections on a socket.
func (s *server) listens(socket string) {
	s.t.Helper()
	socket = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), socket)
	s.eventually("a server at "+socket, func() bool {
		c, err := net.Dial("unix", socket)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
}

func (s *server) spawn(name string, args ...string) {
	s.t.Helper()
	cmd := exec.Command(name, args...)
	if os.Getenv("GGAU_PULSE_LOG") != "" {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.procs = append(s.procs, cmd)
}

func (s *server) kill() {
	for _, p := range s.procs {
		p.Process.Kill()
		p.Wait()
	}
	s.procs = nil
}

// quit ends the server the way a service manager does.
func (s *server) quit() {
	for _, p := range s.procs {
		p.Process.Signal(syscall.SIGTERM)
	}
	for _, p := range s.procs {
		p.Wait()
	}
	s.procs = nil
}

// unload removes the modules of a kind.
func (s *server) unload(module string) {
	s.t.Helper()
	for l := range strings.SplitSeq(s.pactl("list", "short", "modules"), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == module {
			s.pactl("unload-module", f[0])
		}
	}
}

func (s *server) has(kind, name string) bool {
	list, _ := s.try("list", "short", kind)
	return strings.Contains(list, "\t"+name+"\t")
}

// setDefault repeats the request until it holds.
func (s *server) setDefault(kind, name string) {
	s.t.Helper()
	s.eventually(name+" as the default", func() bool {
		s.try("set-default-"+kind, name)
		info, _ := s.try("info")
		return strings.Contains(strings.ToLower(info), "default "+kind+": "+name+"\n")
	})
}

func (s *server) try(args ...string) (string, error) {
	out, err := exec.Command("pactl", args...).Output()
	return strings.TrimSpace(string(out)), err
}

func (s *server) pactl(args ...string) string {
	s.t.Helper()
	out, err := s.try(args...)
	if err != nil {
		s.t.Fatalf("pactl %v: %v", args, err)
	}
	return out
}

// load returns the module's index.
func (s *server) load(module string) string {
	s.t.Helper()
	return s.pactl(append([]string{"load-module"}, strings.Fields(module)...)...)
}

func (s *server) eventually(what string, ok func() bool) {
	s.t.Helper()
	eventually(s.t, what, ok)
}

// eventually polls: what another process does cannot be signaled to us.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// streams lists the streams on a sink or source by index.
func (s *server) streams(kind, device string) []string {
	streams := map[string]string{"sink": "sink-inputs", "source": "source-outputs"}[kind]
	var id string
	for l := range strings.SplitSeq(s.pactl("list", "short", kind+"s"), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == device {
			id = f[0]
		}
	}
	var list []string
	for l := range strings.SplitSeq(s.pactl("list", "short", streams), "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[1] == id {
			list = append(list, f[0])
		}
	}
	return list
}

// move repeats the request until it holds: WirePlumber drops one that comes
// while it is still linking the stream.
func (s *server) move(kind, stream, device string) {
	s.t.Helper()
	command := map[string]string{"sink": "move-sink-input", "source": "move-source-output"}[kind]
	s.eventually("the move to "+device, func() bool {
		s.try(command, stream, device)
		return slices.Contains(s.streams(kind, device), stream)
	})
}

const toneHz, toneLevel = 1000.0, 0.5

// tone renders a sine and counts frames.
type tone struct {
	ch     int
	mu     sync.Mutex
	frames int64
	calls  int
}

func (o *tone) render(dst []float32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range len(dst) / o.ch {
		v := float32(toneLevel * math.Sin(2*math.Pi*toneHz*float64((o.frames+int64(i))%testRate)/testRate))
		for c := range o.ch {
			dst[i*o.ch+c] = v
		}
	}
	o.frames += int64(len(dst) / o.ch)
	o.calls++
}

func (o *tone) count() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.frames
}

// tape keeps the first channel of what was captured.
type tape struct {
	ch      int
	mu      sync.Mutex
	samples []float32
	times   []time.Time // of each block's first frame
	starts  []int
	gap     int64
}

func (r *tape) capture(c driver.Captured) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.times = append(r.times, c.Time)
	r.starts = append(r.starts, len(r.samples))
	r.gap += c.Gap
	for i := 0; i < len(c.Samples); i += r.ch {
		r.samples = append(r.samples, c.Samples[i])
	}
}

func (r *tape) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.samples)
}

func (r *tape) gaps() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gap
}

func (r *tape) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.samples, r.times, r.starts, r.gap = nil, nil, nil, 0
}

// checkSpan checks that the frames and the gaps together cover the time since
// the first frame was captured.
func (r *tape) checkSpan(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	last := len(r.times) - 1
	want := time.Since(r.times[0])
	got := time.Duration(int64(len(r.samples))+r.gap) * time.Second / testRate
	t.Logf("%d frames and a gap of %d in %v", len(r.samples), r.gap, want)
	if (want - got).Abs() > 200*time.Millisecond {
		t.Errorf("%d frames and a gap of %d make %v, not %v", len(r.samples), r.gap, got, want)
	}
	if age := time.Since(r.times[last]); age > 200*time.Millisecond {
		t.Errorf("the last block is %v old", age)
	}
}

type toneStats struct {
	rms    float64
	breaks int     // samples that do not continue the sine
	rate   float64 // frames per second of the capture times
	silent int     // leading samples below the noise level
}

// analyze skips leading silence and the first and last 10 ms of the tone.
func (r *tape) analyze() toneStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	var s toneStats
	x := r.samples
	for s.silent < len(x) && math.Abs(float64(x[s.silent])) < 0.01 {
		s.silent++
	}
	x = x[min(s.silent+480, len(x)):]
	x = x[:max(len(x)-480, 0)]
	k := 2 * math.Cos(2*math.Pi*toneHz/testRate)
	var sum float64
	for i, v := range x {
		sum += float64(v) * float64(v)
		if i >= 2 && math.Abs(k*float64(x[i-1])-float64(x[i-2])-float64(v)) > 0.005 {
			s.breaks++
		}
	}
	s.rms = math.Sqrt(sum / float64(max(len(x), 1)))
	if n := len(r.times); n > 20 {
		a, b := n/4, n-1
		s.rate = float64(r.starts[b]-r.starts[a]) / r.times[b].Sub(r.times[a]).Seconds()
	}
	return s
}

// lostChan makes an OnLost that fails the test when it is called twice.
func lostChan(t *testing.T) (driver.LostFunc, chan error) {
	ch := make(chan error, 1)
	return func(err error) {
		select {
		case ch <- err:
		default:
			t.Errorf("OnLost called again: %v", err)
		}
	}, ch
}

func waitLost(t *testing.T, ch chan error, want error) {
	t.Helper()
	select {
	case err := <-ch:
		if !errors.Is(err, want) {
			t.Fatalf("lost with %v, want %v", err, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("OnLost not called, want %v", want)
	}
}

func notLost(t *testing.T, ch chan error) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("stream lost: %v", err)
	default:
	}
}

func testBackend(t *testing.T) driver.Backend {
	t.Helper()
	b := newBackend(func() (*alsaLib, error) { return nil, errors.New("not in this test") })
	t.Cleanup(func() { b.Close() })
	return b
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openOut(t *testing.T, b driver.Backend, id string, ch int, buffer time.Duration) (driver.Stream, *tone, chan error) {
	t.Helper()
	o := &tone{ch: ch}
	lost, lostCh := lostChan(t)
	s, err := b.OpenOutput(context.Background(), driver.OutputConfig{
		DeviceID: id, Channels: ch, Buffer: buffer, Render: o.render, OnLost: lost,
	})
	check(t, err)
	t.Cleanup(func() { s.Close() })
	check(t, s.Start())
	return s, o, lostCh
}

func openIn(t *testing.T, b driver.Backend, id string, ch int) (driver.Stream, *tape, chan error) {
	t.Helper()
	r := &tape{ch: ch}
	lost, lostCh := lostChan(t)
	s, err := b.OpenInput(context.Background(), driver.InputConfig{
		DeviceID: id, Channels: ch, Capture: r.capture, OnLost: lost,
	})
	check(t, err)
	t.Cleanup(func() { s.Close() })
	check(t, s.Start())
	return s, r, lostCh
}
