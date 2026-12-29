package linuxaudio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
	"github.com/jfreymuth/pulse/proto"
	"golang.org/x/sys/unix"
)

// alsaStream is one PCM or, for duplex, two that run side by side.
type alsaStream struct {
	pcms []*alsaPCM // the output first
	ctl  sync.Mutex // serializes Start and Stop
	lost driver.LostFunc
	echo driver.EchoState
	// ended is set by Close or by the first loss, after which none is reported.
	ended atomic.Bool
}

func openALSA(ctx context.Context, lib *alsaLib, cfg streamConfig) (driver.Duplex, error) {
	if cfg.echo == driver.EchoRequired {
		return nil, fmt.Errorf("%w: ALSA has no echo cancellation", driver.ErrUnsupported)
	}
	s := &alsaStream{lost: cfg.lost, echo: driver.EchoUnavailable}
	if cfg.echo == driver.EchoOff {
		s.echo = driver.EchoDisabled
	}
	// Opening can take long, on a Bluetooth device for one.
	type result struct {
		pcms []*alsaPCM
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		pcms, err := openPCMs(lib, cfg, s.lose)
		ch <- result{pcms, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		s.pcms = r.pcms
	case <-ctx.Done():
		go func() {
			for _, p := range (<-ch).pcms {
				p.lib.close(p.h)
			}
		}()
		return nil, context.Cause(ctx)
	}
	for _, p := range s.pcms {
		go p.work()
	}
	return s, nil
}

func openPCMs(lib *alsaLib, cfg streamConfig, lost func(error)) ([]*alsaPCM, error) {
	var pcms []*alsaPCM
	if c := cfg.out; c != nil {
		p := newPCM(lib, c.channels, lost)
		p.render = c.render
		if err := p.open(c.device, c.buffer, c.period); err != nil {
			return nil, err
		}
		pcms = append(pcms, p)
	}
	if c := cfg.in; c != nil {
		p := newPCM(lib, c.channels, lost)
		p.capture = c.capture
		// A long buffer costs no latency when recording.
		if err := p.open(c.device, max(10*c.period, defaultBuffer), c.period); err != nil {
			for _, p := range pcms {
				lib.close(p.h)
			}
			return nil, err
		}
		pcms = append(pcms, p)
	}
	return pcms, nil
}

func (s *alsaStream) Start() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()
	for i, p := range s.pcms {
		if err := p.control(true); err != nil {
			for _, p := range s.pcms[:i] {
				p.control(false)
			}
			return err
		}
	}
	return nil
}

func (s *alsaStream) Stop() error {
	s.ctl.Lock()
	defer s.ctl.Unlock()
	for _, p := range s.pcms {
		if err := p.control(false); err != nil && !errors.Is(err, driver.ErrClosed) {
			return err
		}
	}
	return nil
}

func (s *alsaStream) Close() error {
	s.ended.Store(true)
	me, inside := goid(), false
	for _, p := range s.pcms {
		p.shut()
		inside = inside || p.owner.Load() == me
	}
	if !inside {
		for _, p := range s.pcms {
			<-p.done
		}
	}
	return nil
}

// lose is called from a worker when its device fails.
func (s *alsaStream) lose(err error) {
	go func() {
		for _, other := range s.pcms {
			other.shut()
			<-other.done
		}
		if s.ended.CompareAndSwap(false, true) && s.lost != nil {
			s.lost(err)
		}
	}()
}

func (s *alsaStream) Latency() (time.Duration, bool) {
	d := s.pcms[0].latency.Load()
	return time.Duration(d), d > 0
}

func (s *alsaStream) Echo() driver.EchoState { return s.echo }

// alsaPCM is one ALSA device. All calls on it, and all callbacks, come from its
// worker goroutine.
type alsaPCM struct {
	lib     *alsaLib
	h       uintptr
	ch      int
	buffer  int // frames, as are the next two
	period  int
	render  driver.RenderFunc
	capture driver.CaptureFunc // set instead of render
	lost    func(error)

	buf     []float32
	clock   captureClock
	pace    throttle
	latency atomic.Int64
	owner   atomic.Uint64

	cmd  chan alsaCmd
	quit chan struct{}
	done chan struct{} // closed when the worker has ended
	once sync.Once     // closes quit
}

type alsaCmd struct {
	run   bool
	reply chan error
}

func newPCM(lib *alsaLib, channels int, lost func(error)) *alsaPCM {
	return &alsaPCM{
		lib: lib, ch: channels, lost: lost,
		cmd: make(chan alsaCmd), quit: make(chan struct{}), done: make(chan struct{}),
	}
}

// open opens a device, directly or through the plug plugin if it does not take
// float32 at 48 kHz itself. Another card stands in for the default device only
// when there is no default device, not when that is busy or fails.
func (p *alsaPCM) open(id string, buffer, period time.Duration) error {
	kind, stream := driver.Output, int32(sndPlayback)
	if p.render == nil {
		kind, stream = driver.Input, sndCapture
	}
	var names []string
	if id == "" {
		names = append(names, sndDefaultDevice)
		for _, d := range p.lib.devices(kind) {
			if strings.Contains(d.ID, ":") {
				names = append(names, d.ID)
			}
		}
	} else {
		names = append(names, id)
	}
	var missing error
	for _, name := range names {
		err := p.openPlugged(name, stream, buffer, period)
		if !errors.Is(err, driver.ErrNoDevice) {
			return err
		}
		missing = cmp.Or(missing, err)
	}
	return missing
}

func (p *alsaPCM) openPlugged(name string, stream int32, buffer, period time.Duration) error {
	err := p.openName(name, stream, buffer, period)
	if err == nil {
		return nil
	}
	for _, final := range []error{driver.ErrNoDevice, driver.ErrBusy, driver.ErrPermission} {
		if errors.Is(err, final) {
			return fmt.Errorf("%q: %w", name, err) // so it would be through the plugin
		}
	}
	if p.openName("plug:'"+name+"'", stream, buffer, period) == nil {
		return nil
	}
	return fmt.Errorf("%q: %w", name, err)
}

func (p *alsaPCM) openName(name string, stream int32, buffer, period time.Duration) error {
	var h uintptr
	if r := p.lib.open(&h, name, stream, sndNonblock); r < 0 {
		return p.lib.error("open", r)
	}
	p.h = h
	if err := p.configure(uint(frames(buffer)), uint(frames(period))); err != nil {
		p.lib.close(h)
		return err
	}
	p.buf = make([]float32, p.period*p.ch)
	p.pace.limit = float64(p.buffer + 2*p.period)
	return nil
}

func (p *alsaPCM) configure(buffer, period uint) error {
	l, h := p.lib, p.h
	format := int32(sndFloatLE)
	if nativeFloat == proto.FormatFloat32BE {
		format = sndFloatBE
	}
	rate := uint32(driver.SampleRate)
	var hw uintptr
	if r := l.hwMalloc(&hw); r < 0 {
		return l.error("hw_params_malloc", r)
	}
	defer l.hwFree(hw)
	for _, step := range []struct {
		op  string
		set func() int32
	}{
		{"hw_params_any", func() int32 { return l.hwAny(h, hw) }},
		{"set_access", func() int32 { return l.hwAccess(h, hw, sndInterleaved) }},
		{"set_format", func() int32 { return l.hwFormat(h, hw, format) }},
		{"set_channels", func() int32 { return l.hwChannels(h, hw, uint32(p.ch)) }},
		{"set_rate_resample", func() int32 { return l.hwResample(h, hw, sndResample) }},
		{"set_rate_near", func() int32 { return l.hwRate(h, hw, &rate, nil) }},
		{"set_buffer_size_near", func() int32 { return l.hwBuffer(h, hw, &buffer) }},
		{"set_period_size_near", func() int32 { return l.hwPeriod(h, hw, &period, nil) }},
		{"hw_params", func() int32 { return l.hwInstall(h, hw) }},
	} {
		if r := step.set(); r < 0 {
			return l.error(step.op, r)
		}
	}
	if rate != driver.SampleRate {
		return fmt.Errorf("%w: ALSA device runs at %d Hz", driver.ErrUnsupported, rate)
	}
	if period == 0 || buffer < period {
		return fmt.Errorf("%w: ALSA buffer of %d and period of %d frames", driver.ErrUnsupported, buffer, period)
	}
	p.buffer, p.period = int(buffer), int(period)

	var sw uintptr
	if r := l.swMalloc(&sw); r < 0 {
		return l.error("sw_params_malloc", r)
	}
	defer l.swFree(sw)
	if r := l.swCurrent(h, sw); r < 0 {
		return l.error("sw_params_current", r)
	}
	// Play once the buffer is full, so that it is full again after an underrun.
	threshold := buffer / period * period
	if p.render == nil {
		threshold = 1
	}
	if r := l.swThreshold(h, sw, threshold); r < 0 {
		return l.error("set_start_threshold", r)
	}
	if r := l.swAvailMin(h, sw, period); r < 0 {
		return l.error("set_avail_min", r)
	}
	if r := l.swInstall(h, sw); r < 0 {
		return l.error("sw_params", r)
	}
	return nil
}

// control starts or stops the device and waits until that is done.
func (p *alsaPCM) control(run bool) error {
	c := alsaCmd{run, make(chan error, 1)}
	select {
	case p.cmd <- c:
		return <-c.reply
	case <-p.done:
		return driver.ErrClosed
	}
}

func (p *alsaPCM) shut() { p.once.Do(func() { close(p.quit) }) }

func (p *alsaPCM) work() {
	defer close(p.done)
	defer p.lib.close(p.h)
	p.owner.Store(goid())
	running := false
	idle := make(chan time.Time)
	ready := make(chan time.Time)
	close(ready)
	var paceTimer *time.Timer
	defer func() {
		if paceTimer != nil {
			paceTimer.Stop()
		}
	}()
	for {
		next := (<-chan time.Time)(idle)
		if running {
			next = ready
			if d := p.pace.wait(p.period, time.Now()); d > 0 {
				if paceTimer == nil {
					paceTimer = time.NewTimer(d)
				} else {
					paceTimer.Reset(d)
				}
				next = paceTimer.C
			}
		}
		select {
		case <-p.quit:
			p.lib.drop(p.h)
			return
		case c := <-p.cmd:
			if paceTimer != nil {
				paceTimer.Stop()
			}
			var err error
			if c.run != running {
				err = p.switchTo(c.run)
				running = c.run && err == nil
			}
			c.reply <- err
			continue
		case <-next:
		}
		// The select above picks at random when it could also stop.
		if p.stopping() {
			continue
		}
		if err := p.transfer(); err != nil {
			p.lib.drop(p.h)
			p.latency.Store(0)
			if !errors.Is(err, driver.ErrNoDevice) {
				// EIO, for one, can pass or mean that the device is gone.
				// Opening it again tells.
				err = fmt.Errorf("%w: %v", driver.ErrDeviceChanged, err)
			}
			p.lost(err)
			return
		}
	}
}

func (p *alsaPCM) stopping() bool {
	select {
	case <-p.quit:
		return true
	default:
		return false
	}
}

func (p *alsaPCM) switchTo(run bool) error {
	p.latency.Store(0)
	if !run {
		p.lib.drop(p.h) // fails only when the device is gone, which is stopped too
		return nil
	}
	p.clock.reset()
	p.pace.reset()
	return p.restart()
}

func (p *alsaPCM) restart() error {
	if r := p.lib.prepare(p.h); r < 0 {
		return p.lib.error("prepare", r)
	}
	if p.capture != nil {
		if r := p.lib.start(p.h); r < 0 {
			return p.lib.error("start", r)
		}
	}
	return nil
}

// transfer moves up to one period, or waits a moment for the device.
func (p *alsaPCM) transfer() error {
	avail := p.lib.avail(p.h)
	if avail < 0 {
		return p.recover(int32(avail))
	}
	if avail < p.period {
		if r := p.lib.wait(p.h, sndPollMs); r < 0 {
			return p.recover(r)
		}
		return nil
	}
	p.pace.take(p.period, time.Now())
	if p.capture != nil {
		return p.read(avail)
	}
	return p.write()
}

func (p *alsaPCM) write() error {
	p.render(p.buf)
	rendered := time.Now()
	for buf := p.buf; len(buf) > 0; {
		n := p.lib.writei(p.h, buf, uint(len(buf)/p.ch))
		switch {
		case n == -int(unix.EAGAIN):
			if p.stopping() {
				return nil
			}
			n = int(p.lib.wait(p.h, sndPollMs))
			if n >= 0 {
				continue
			}
			fallthrough
		case n < 0:
			if err := p.recover(int32(n)); err != nil {
				return err
			}
		default:
			buf = buf[n*p.ch:]
		}
	}
	var delay int
	if p.lib.delay(p.h, &delay) == 0 && delay > 0 {
		d := frameTime(int64(delay)) + time.Since(rendered)
		p.latency.Store(int64(smooth(time.Duration(p.latency.Load()), d)))
	}
	return nil
}

func (p *alsaPCM) read(avail int) error {
	now := time.Now()
	n := p.lib.readi(p.h, p.buf, uint(p.period))
	if n == -int(unix.EAGAIN) {
		return nil
	}
	if n < 0 {
		return p.recover(int32(n))
	}
	if n == 0 {
		return nil
	}
	// The newest of the available frames was captured just now.
	first := now.Add(-frameTime(int64(max(avail, n))))
	p.clock.track(first)
	gap, at := p.clock.next(n, first.Add(frameTime(int64(n))))
	if age := now.Sub(at); age > 0 {
		p.latency.Store(int64(smooth(time.Duration(p.latency.Load()), age)))
	}
	p.capture(driver.Captured{Samples: p.buf[:n*p.ch], Gap: gap, Time: at})
	return nil
}

// recover restarts the device after an overrun, an underrun or a suspend. What
// it recorded and could not deliver counts as lost at the next read.
func (p *alsaPCM) recover(code int32) error {
	switch unix.Errno(-code) {
	case unix.EPIPE:
	case unix.ESTRPIPE:
		p.clock.restart()
		for {
			r := p.lib.resume(p.h)
			if r == 0 {
				return nil
			}
			if r != -int32(unix.EAGAIN) {
				break // the driver cannot resume, so start over
			}
			select {
			case <-p.quit:
				return nil
			case <-time.After(sndPollMs * time.Millisecond):
			}
		}
	case unix.EAGAIN, unix.EINTR:
		return nil
	default:
		return p.lib.error("transfer", code)
	}
	p.clock.restart()
	return p.restart()
}

// throttle keeps devices without a clock, such as ALSA's null and file plugins,
// near real time. A real device never reaches the limit.
type throttle struct {
	limit  float64 // frames
	budget float64
	last   time.Time
}

const throttleRate = driver.SampleRate * 1.02

func (t *throttle) reset() { t.budget, t.last = t.limit, time.Time{} }

func (t *throttle) refill(now time.Time) {
	if !t.last.IsZero() {
		if d := now.Sub(t.last); d > 0 {
			t.budget = min(t.limit, t.budget+d.Seconds()*throttleRate)
		}
	}
	t.last = now
}

// wait tells how long to hold back before moving n frames.
func (t *throttle) wait(n int, now time.Time) time.Duration {
	t.refill(now)
	if t.budget >= float64(n) {
		return 0
	}
	return time.Duration((float64(n) - t.budget) / throttleRate * float64(time.Second))
}

func (t *throttle) take(n int, now time.Time) {
	t.refill(now)
	t.budget -= float64(n)
}
