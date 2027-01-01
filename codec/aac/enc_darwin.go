//go:build darwin

package aac

import (
	"fmt"
	"math"
	"runtime"
	"structs"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ggstaxx/ggau"
)

const (
	frameworkAudioToolbox = "/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox"

	atFormatLinearPCM = 'l'<<24 | 'p'<<16 | 'c'<<8 | 'm'
	atFormatMPEG4AAC  = 'a'<<24 | 'a'<<16 | 'c'<<8 | ' '

	atFlagFloat  = 1 << 0
	atFlagPacked = 1 << 3

	atPropEncodeBitRate            = 'b'<<24 | 'r'<<16 | 'a'<<8 | 't'
	atPropApplicableEncodeBitRates = 'a'<<24 | 'e'<<16 | 'b'<<8 | 'r'
	atPropCompressionMagicCookie   = 'c'<<24 | 'm'<<16 | 'g'<<8 | 'c'
	atPropMaxOutputPacketSize      = 'x'<<24 | 'o'<<16 | 'p'<<8 | 's'
	atPropPrimeInfo                = 'p'<<24 | 'r'<<16 | 'i'<<8 | 'm'
	atPropCurrentOutputStreamDesc  = 'a'<<24 | 'c'<<16 | 'o'<<8 | 'd'

	// atErrNeedMore is a custom non-zero OSStatus returned from the input
	// callback to pause AudioConverterFillComplexBuffer without triggering EOF
	// drain when the caller's current chunk has been consumed.
	atErrNeedMore int32 = 'm'<<24 | 'o'<<16 | 'r'<<8 | 'e'

	atErrFormatNotSupported int32 = 'f'<<24 | 'm'<<16 | 't'<<8 | '?'
	atErrUnsupportedFormat  int32 = '!'<<24 | 'd'<<16 | 'a'<<8 | 't'
)

type atStreamDesc struct {
	_               structs.HostLayout
	rate            float64
	id              uint32
	flags           uint32
	bytesPerPacket  uint32
	framesPerPacket uint32
	bytesPerFrame   uint32
	channels        uint32
	bitsPerChannel  uint32
	reserved        uint32
}

type atBuffer struct {
	_        structs.HostLayout
	channels uint32
	size     uint32
	data     unsafe.Pointer
}

type atBufferList struct {
	_   structs.HostLayout
	n   uint32
	buf atBuffer
}

type atPacketDesc struct {
	_                      structs.HostLayout
	startOffset            int64
	variableFramesInPacket uint32
	dataByteSize           uint32
}

type atPrimeInfo struct {
	_              structs.HostLayout
	leadingFrames  uint32
	trailingFrames uint32
}

type atValueRange struct {
	_   structs.HostLayout
	min float64
	max float64
}

type atAPI struct {
	newConv     func(in, out *atStreamDesc, conv *uintptr) int32
	dispose     func(conv uintptr) int32
	getPropInfo func(conv uintptr, prop uint32, size *uint32, writable *uint8) int32
	getProp     func(conv uintptr, prop uint32, size *uint32, data unsafe.Pointer) int32
	setProp     func(conv uintptr, prop uint32, size uint32, data unsafe.Pointer) int32
	fillComplex func(conv, proc, user uintptr, ioPackets *uint32, outData *atBufferList, outDesc *atPacketDesc) int32
}

var loadAudioToolbox = sync.OnceValues(func() (*atAPI, error) {
	lib, err := purego.Dlopen(frameworkAudioToolbox, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, unsupported("open AudioToolbox: %v", err)
	}
	var api atAPI
	bind := func(fptr any, name string) error {
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return unsupported("AudioToolbox symbol %s: %v", name, err)
		}
		purego.RegisterFunc(fptr, sym)
		return nil
	}
	for _, b := range []struct {
		fptr any
		name string
	}{
		{&api.newConv, "AudioConverterNew"},
		{&api.dispose, "AudioConverterDispose"},
		{&api.getPropInfo, "AudioConverterGetPropertyInfo"},
		{&api.getProp, "AudioConverterGetProperty"},
		{&api.setProp, "AudioConverterSetProperty"},
		{&api.fillComplex, "AudioConverterFillComplexBuffer"},
	} {
		if err := bind(b.fptr, b.name); err != nil {
			return nil, err
		}
	}
	return &api, nil
})

// Shared callback for all AudioToolbox AAC encoders because purego never frees
// callbacks. Each active encoder is looked up by handle.
var atInputProc = sync.OnceValue(func() uintptr {
	return purego.NewCallback(onATInput)
})

var atHandles = struct {
	mu   sync.RWMutex
	next uintptr
	m    map[uintptr]*atEncoder
}{
	m: make(map[uintptr]*atEncoder),
}

func registerATEncoder(e *atEncoder) uintptr {
	atHandles.mu.Lock()
	defer atHandles.mu.Unlock()
	atHandles.next++
	h := atHandles.next
	atHandles.m[h] = e
	return h
}

func unregisterATEncoder(h uintptr) {
	if h == 0 {
		return
	}
	atHandles.mu.Lock()
	delete(atHandles.m, h)
	atHandles.mu.Unlock()
}

func lookupATEncoder(h uintptr) *atEncoder {
	atHandles.mu.RLock()
	e := atHandles.m[h]
	atHandles.mu.RUnlock()
	return e
}

func onATInput(_ uintptr, ioPackets *uint32, ioData *atBufferList, _ uintptr, handle uintptr) int32 {
	e := lookupATEncoder(handle)
	if e == nil {
		*ioPackets = 0
		ioData.n = 1
		ioData.buf = atBuffer{}
		return 0
	}
	rem := len(e.inPCM)/e.ch - e.inOff
	if rem <= 0 {
		*ioPackets = 0
		ioData.n = 1
		ioData.buf = atBuffer{}
		if e.eof {
			return 0
		}
		return atErrNeedMore
	}
	n := min(int(*ioPackets), rem)
	base := e.inOff * e.ch
	ioData.n = 1
	ioData.buf = atBuffer{
		channels: uint32(e.ch),
		size:     uint32(n * e.ch * 4),
		data:     unsafe.Pointer(&e.inPCM[base]),
	}
	e.inOff += n
	*ioPackets = uint32(n)
	return 0
}

type atEncoder struct {
	api    *atAPI
	conv   uintptr
	handle uintptr
	ch     int
	bps    int
	asc    []byte
	outBuf []byte

	inPCM []float32
	inOff int
	eof   bool
}

func openPlatformEncoder(f ggau.Format, bitrate int) (packetEncoder, error) {
	api, err := loadAudioToolbox()
	if err != nil {
		return nil, err
	}
	ch := uint32(f.Channels)
	inDesc := atStreamDesc{
		rate:            float64(f.SampleRate),
		id:              atFormatLinearPCM,
		flags:           atFlagFloat | atFlagPacked,
		bytesPerPacket:  4 * ch,
		framesPerPacket: 1,
		bytesPerFrame:   4 * ch,
		channels:        ch,
		bitsPerChannel:  32,
	}
	outDesc := atStreamDesc{
		rate:            float64(f.SampleRate),
		id:              atFormatMPEG4AAC,
		framesPerPacket: aacFrameSize,
		channels:        ch,
	}
	var conv uintptr
	if st := api.newConv(&inDesc, &outDesc, &conv); st != 0 {
		if st == atErrFormatNotSupported || st == atErrUnsupportedFormat {
			return nil, unsupported("AudioToolbox does not support %d Hz %d-channel AAC", f.SampleRate, f.Channels)
		}
		return nil, atError("AudioConverterNew", st)
	}

	e := &atEncoder{
		api:  api,
		conv: conv,
		ch:   f.Channels,
	}
	if err := e.configure(f, bitrate); err != nil {
		e.close()
		return nil, err
	}
	e.handle = registerATEncoder(e)
	return e, nil
}

func (e *atEncoder) configure(f ggau.Format, wantBitrate int) error {
	target := e.pickBitrate(wantBitrate)
	if target > 0 {
		br := uint32(target)
		if st := e.api.setProp(e.conv, atPropEncodeBitRate, 4, unsafe.Pointer(&br)); st != 0 {
			return atError("set encode bitrate", st)
		}
		e.bps = int(br)
	} else {
		var br uint32
		sz := uint32(4)
		if e.api.getProp(e.conv, atPropEncodeBitRate, &sz, unsafe.Pointer(&br)) == 0 {
			e.bps = int(br)
		} else {
			e.bps = wantBitrate
		}
	}

	var maxPkt uint32
	sz := uint32(4)
	if st := e.api.getProp(e.conv, atPropMaxOutputPacketSize, &sz, unsafe.Pointer(&maxPkt)); st != 0 {
		return atError("get max output packet size", st)
	}
	if maxPkt < 1536 {
		maxPkt = 1536
	}
	e.outBuf = make([]byte, maxPkt)

	e.asc = e.readASC(f)
	return nil
}

// pickBitrate selects the applicable AudioToolbox bitrate closest to want.
func (e *atEncoder) pickBitrate(want int) int {
	var size uint32
	var writable uint8
	if e.api.getPropInfo(e.conv, atPropApplicableEncodeBitRates, &size, &writable) != 0 || size == 0 {
		return want
	}
	elemSize := int(unsafe.Sizeof(atValueRange{}))
	n := int(size) / elemSize
	if n == 0 {
		return want
	}
	ranges := make([]atValueRange, n)
	if e.api.getProp(e.conv, atPropApplicableEncodeBitRates, &size, unsafe.Pointer(&ranges[0])) != 0 {
		return want
	}
	got := min(int(size)/elemSize, len(ranges))
	best := 0
	bestDist := math.MaxFloat64
	w := float64(want)
	for _, r := range ranges[:got] {
		if r.max <= 0 {
			continue
		}
		cand := math.Max(r.min, math.Min(r.max, w))
		if d := math.Abs(cand - w); d < bestDist {
			bestDist = d
			best = int(math.Round(cand))
		}
	}
	if best == 0 {
		return want
	}
	return best
}

func (e *atEncoder) readASC(f ggau.Format) []byte {
	var size uint32
	var writable uint8
	if e.api.getPropInfo(e.conv, atPropCompressionMagicCookie, &size, &writable) == 0 && size > 0 {
		cookie := make([]byte, size)
		if e.api.getProp(e.conv, atPropCompressionMagicCookie, &size, unsafe.Pointer(&cookie[0])) == 0 {
			if asc := decoderInfo(cookie[:min(int(size), len(cookie))]); len(asc) > 0 {
				return append([]byte(nil), asc...)
			}
		}
	}
	return makeAudioSpecificConfig(f.SampleRate, f.Channels)
}

func (e *atEncoder) config() []byte { return e.asc }
func (e *atEncoder) bitrate() int   { return e.bps }

func (e *atEncoder) encode(pcm []float32, emit func(unit []byte) error) error {
	if len(pcm) == 0 {
		return nil
	}
	e.inPCM = pcm
	e.inOff = 0
	e.eof = false
	defer func() {
		e.inPCM = nil
		e.inOff = 0
	}()
	return e.pump(emit)
}

func (e *atEncoder) flush(emit func(unit []byte) error) (leading, trailing int64, err error) {
	e.inPCM = nil
	e.inOff = 0
	e.eof = true
	if err := e.pump(emit); err != nil {
		return 0, -1, err
	}
	var prime atPrimeInfo
	sz := uint32(unsafe.Sizeof(prime))
	if e.api.getProp(e.conv, atPropPrimeInfo, &sz, unsafe.Pointer(&prime)) == 0 {
		return int64(prime.leadingFrames), int64(prime.trailingFrames), nil
	}
	return 0, -1, nil
}

func (e *atEncoder) pump(emit func(unit []byte) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&e.outBuf[0])
	if len(e.inPCM) > 0 {
		pinner.Pin(&e.inPCM[0])
	}

	proc := atInputProc()
	for {
		var numPkts uint32 = 1
		var desc atPacketDesc
		abl := atBufferList{
			n: 1,
			buf: atBuffer{
				channels: uint32(e.ch),
				size:     uint32(len(e.outBuf)),
				data:     unsafe.Pointer(&e.outBuf[0]),
			},
		}
		st := e.api.fillComplex(e.conv, proc, e.handle, &numPkts, &abl, &desc)
		if numPkts > 0 && desc.dataByteSize > 0 {
			bufLen := int64(len(e.outBuf))
			pktLen := int64(desc.dataByteSize)
			if desc.startOffset < 0 || pktLen > bufLen || desc.startOffset > bufLen-pktLen {
				return fmt.Errorf("aac: AudioToolbox packet out of bounds (%d+%d > %d)", desc.startOffset, pktLen, bufLen)
			}
			start := int(desc.startOffset)
			if err := emit(e.outBuf[start : start+int(pktLen)]); err != nil {
				return err
			}
		}
		if st == atErrNeedMore {
			return nil
		}
		if st != 0 {
			return atError("AudioConverterFillComplexBuffer", st)
		}
		if numPkts == 0 {
			return nil
		}
	}
}

func (e *atEncoder) close() {
	if e.handle != 0 {
		unregisterATEncoder(e.handle)
		e.handle = 0
	}
	if e.conv != 0 {
		e.api.dispose(e.conv)
		e.conv = 0
	}
}

func atError(call string, status int32) error {
	b := []byte{byte(status >> 24), byte(status >> 16), byte(status >> 8), byte(status)}
	printable := true
	for _, c := range b {
		if c < ' ' || c > '~' {
			printable = false
			break
		}
	}
	if printable {
		return fmt.Errorf("aac: AudioToolbox %s: status '%s'", call, b)
	}
	return fmt.Errorf("aac: AudioToolbox %s: status %d", call, status)
}
