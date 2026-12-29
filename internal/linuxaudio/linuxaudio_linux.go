package linuxaudio

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ggstaxx/ggau/internal/driver"
)

const (
	defaultBuffer = 100 * time.Millisecond
	minBuffer     = 10 * time.Millisecond
	maxBuffer     = 2 * time.Second

	duplexBuffer = 40 * time.Millisecond
	duplexPeriod = 10 * time.Millisecond
	inputPeriod  = 20 * time.Millisecond

	// serverReturn is how long an open waits for a sound server that answered
	// before to come back from a restart.
	serverReturn = 5 * time.Second
	// deviceReturn is how long after that a device may be missing because the
	// server has not found it yet.
	deviceReturn = 5 * time.Second
	// serverLeaving is how long a server that shuts down may take between
	// removing its devices and closing the connection.
	serverLeaving = 500 * time.Millisecond

	pollInterval = 100 * time.Millisecond
)

type backend struct {
	ctx    context.Context // ends at Close
	cancel context.CancelFunc
	alsa   func() (*alsaLib, error)
	// servers lists where to look for a sound server.
	servers func() []address

	mu    sync.Mutex
	name  string
	pulse bool // a sound server has answered, so ALSA is out of the question
	// A restart shows as a broken connection, a refused one or a new cookie.
	gone     bool
	cookie   uint32
	returned time.Time // when a server first answered after a restart
}

// New returns the backend. It connects to nothing: a machine without audio
// lists no devices and reports ErrNoDevice when a stream is opened.
func New() (driver.Backend, error) { return newBackend(loadALSA), nil }

func newBackend(alsa func() (*alsaLib, error)) *backend {
	ctx, cancel := context.WithCancel(context.Background())
	servers := func() []address { return pulseServers(hostEnv()) }
	return &backend{ctx: ctx, cancel: cancel, alsa: alsa, servers: servers, name: "linux"}
}

// Name is "pulseaudio", "pipewire" or "alsa", whichever answered last, and
// "linux" before the first use.
func (b *backend) Name() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.name
}

func (b *backend) Close() error {
	b.cancel()
	return nil
}

// join returns a context that also ends when the backend closes.
func (b *backend) join(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	if b.ctx.Err() != nil {
		cancel(driver.ErrClosed)
	}
	stop := context.AfterFunc(b.ctx, func() { cancel(driver.ErrClosed) })
	return ctx, func() { stop(); cancel(nil) }
}

// connect reaches the sound server once.
func (b *backend) connect(ctx context.Context, event func(any)) (*pulseConn, error) {
	c, err := dialPulse(ctx, b.servers(), event, b.serverGone)
	if ctx.Err() != nil {
		if c != nil {
			c.fail(driver.ErrClosed)
		}
		return nil, context.Cause(ctx)
	}
	if err != nil {
		if errors.Is(err, errNoServer) {
			b.serverGone()
		}
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pulse && (b.gone || c.cookie != b.cookie) {
		b.returned = time.Now()
	}
	b.pulse, b.name = true, c.name
	b.gone, b.cookie = false, c.cookie
	return c, nil
}

func (b *backend) serverGone() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gone = true
}

// settling tells whether the server restarted so recently that a missing
// device may still turn up.
func (b *backend) settling() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.returned.IsZero() && time.Since(b.returned) < deviceReturn
}

// reconnect is connect, but gives a server that answered before time to come
// back. It fails with errNoServer only when there never was a server.
func (b *backend) reconnect(ctx context.Context, event func(any)) (*pulseConn, error) {
	limit := time.NewTimer(serverReturn)
	defer limit.Stop()
	for {
		c, err := b.connect(ctx, event)
		if !errors.Is(err, errNoServer) || !b.usesPulse() {
			return c, err
		}
		select {
		case <-time.After(pollInterval):
		case <-limit.C:
			return nil, fmt.Errorf("%w: %v", driver.ErrNoDevice, err)
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

func (b *backend) usesPulse() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pulse
}

// useALSA loads libasound. A machine without it has no audio at all.
func (b *backend) useALSA() (*alsaLib, error) {
	lib, err := b.alsa()
	if err != nil {
		return nil, fmt.Errorf("%w: no sound server and no ALSA: %w", driver.ErrNoDevice, err)
	}
	b.mu.Lock()
	b.name = "alsa"
	b.mu.Unlock()
	return lib, nil
}

func (b *backend) Devices(ctx context.Context, kind driver.Kind) ([]driver.DeviceInfo, error) {
	ctx, cancel := b.join(ctx)
	defer cancel()
	c, err := b.connect(ctx, nil)
	if errors.Is(err, errNoServer) {
		if b.usesPulse() {
			return nil, fmt.Errorf("%w: %w", driver.ErrNoDevice, err)
		}
		lib, err := b.useALSA()
		if err != nil {
			return nil, nil
		}
		return lib.devices(kind), nil
	}
	if err != nil {
		return nil, err
	}
	defer c.fail(driver.ErrClosed)
	defer context.AfterFunc(ctx, func() { c.fail(driver.ErrClosed) })()
	list, err := c.devices(kind)
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return list, err
}

func (b *backend) Watch(fn func()) (func(), error) {
	ctx, cancel := context.WithCancel(b.ctx)
	w := &pulseWatch{b: b, fn: fn}
	c, err := w.connect(ctx)
	if err != nil {
		cancel()
		if errors.Is(err, errNoServer) {
			return nil, fmt.Errorf("%w: device changes: %w", driver.ErrUnsupported, err)
		}
		return nil, err
	}
	go w.run(ctx, c)
	return cancel, nil
}

func (b *backend) OpenOutput(ctx context.Context, cfg driver.OutputConfig) (driver.Stream, error) {
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	buffer := cfg.Buffer
	if buffer <= 0 {
		buffer = defaultBuffer
	}
	buffer = min(max(buffer, minBuffer), maxBuffer)
	return b.open(ctx, streamConfig{
		out: &outConfig{
			device: cfg.DeviceID, channels: cfg.Channels, buffer: buffer,
			period: min(max(buffer/4, 5*time.Millisecond), 20*time.Millisecond),
			render: cfg.Render,
		},
		lost: cfg.OnLost, echo: driver.EchoOff,
	})
}

func (b *backend) OpenInput(ctx context.Context, cfg driver.InputConfig) (driver.Stream, error) {
	if err := checkChannels(cfg.Channels); err != nil {
		return nil, err
	}
	return b.open(ctx, streamConfig{
		in: &inConfig{
			device: cfg.DeviceID, loopback: cfg.Loopback,
			channels: cfg.Channels, period: inputPeriod, capture: cfg.Capture,
		},
		lost: cfg.OnLost, echo: driver.EchoOff,
	})
}

func (b *backend) OpenDuplex(ctx context.Context, cfg driver.DuplexConfig) (driver.Duplex, error) {
	if err := checkChannels(cfg.OutputChannels); err != nil {
		return nil, err
	}
	return b.open(ctx, streamConfig{
		out: &outConfig{
			device: cfg.OutputID, channels: cfg.OutputChannels, buffer: duplexBuffer,
			period: duplexPeriod, render: cfg.Render,
		},
		in:   &inConfig{device: cfg.InputID, channels: 1, period: duplexPeriod, capture: cfg.Capture},
		lost: cfg.OnLost, echo: cfg.Echo,
	})
}

// streamConfig describes an output, an input or, with both, a duplex stream.
type streamConfig struct {
	out  *outConfig
	in   *inConfig
	lost driver.LostFunc
	echo driver.EchoMode
}

type outConfig struct {
	device         string
	channels       int
	buffer, period time.Duration
	render         driver.RenderFunc
}

type inConfig struct {
	device   string
	loopback bool // device is a sink, whose monitor is recorded
	channels int
	period   time.Duration
	capture  driver.CaptureFunc
}

func (b *backend) open(ctx context.Context, cfg streamConfig) (driver.Duplex, error) {
	ctx, cancel := b.join(ctx)
	defer cancel()
	for waited := false; ; waited = true {
		s, err := b.openPulse(ctx, cfg)
		if err == nil {
			return s, nil
		}
		if errors.Is(err, errNoServer) {
			if cfg.in != nil && cfg.in.loopback {
				return nil, fmt.Errorf("%w: ALSA cannot record what is played", driver.ErrUnsupported)
			}
			lib, err := b.useALSA()
			if err != nil {
				return nil, err
			}
			return openALSA(ctx, lib, cfg)
		}
		if !errors.Is(err, driver.ErrNoDevice) && !errors.Is(err, errNoEcho) {
			return nil, err
		}
		if !b.settling() {
			if waited {
				err = fmt.Errorf("%w: missing since the sound server restarted: %v", driver.ErrDeviceChanged, err)
			}
			return nil, err
		}
		select {
		case <-time.After(pollInterval):
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

func (b *backend) openPulse(ctx context.Context, cfg streamConfig) (*pulseStream, error) {
	s := newPulseStream(cfg)
	c, err := b.reconnect(ctx, s.event)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.fail(driver.ErrClosed) })
	if err = s.open(c); err != nil && !b.settling() {
		err = s.explain(err)
	}
	if !stop() {
		err = context.Cause(ctx)
	}
	if err != nil {
		c.fail(driver.ErrClosed)
		return nil, err
	}
	go s.work()
	return s, nil
}

func checkChannels(n int) error {
	if n != 1 && n != 2 {
		return fmt.Errorf("%w: %d channels", driver.ErrUnsupported, n)
	}
	return nil
}
