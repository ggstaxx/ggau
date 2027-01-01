//go:build darwin

package native

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"structs"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/ggstaxx/ggau"
)

const (
	frameworkAudioToolbox   = "/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox"
	frameworkCoreFoundation = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"

	atFormatLinearPCM = 'l'<<24 | 'p'<<16 | 'c'<<8 | 'm'
	atFlagFloat       = 1 << 0
	atFlagPacked      = 1 << 3

	extPropFileDataFormat   = 'f'<<24 | 'f'<<16 | 'm'<<8 | 't'
	extPropClientDataFormat = 'c'<<24 | 'f'<<16 | 'm'<<8 | 't'
	extPropFileLengthFrames = '#'<<24 | 'f'<<16 | 'r'<<8 | 'm'

	atErrFileNotFound        int32 = -43
	atErrUnsupportedFileType int32 = 't'<<24 | 'y'<<16 | 'p'<<8 | '?'
	atErrUnsupportedDataFmt  int32 = 'f'<<24 | 'm'<<16 | 't'<<8 | '?'
	atErrReadFailed          int32 = -36 // ioErr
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

type darwinAPI struct {
	cfURLFromFS func(alloc uintptr, buf *byte, length int, isDir bool) uintptr
	cfRelease   func(cf uintptr)

	extOpenURL      func(url uintptr, out *uintptr) int32
	extWrapAudioID  func(af uintptr, forWriting bool, out *uintptr) int32
	extGetProp      func(ext uintptr, prop uint32, size *uint32, data unsafe.Pointer) int32
	extSetProp      func(ext uintptr, prop uint32, size uint32, data unsafe.Pointer) int32
	extRead         func(ext uintptr, ioFrames *uint32, ioData *atBufferList) int32
	extSeek         func(ext uintptr, frame int64) int32
	extDispose      func(ext uintptr) int32
	afOpenCallbacks func(client, readProc, writeProc, getSizeProc, setSizeProc uintptr, hint uint32, out *uintptr) int32
	afClose         func(af uintptr) int32
}

var loadDarwinAPI = sync.OnceValues(func() (*darwinAPI, error) {
	cf, err := purego.Dlopen(frameworkCoreFoundation, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, unsupported("open CoreFoundation: %v", err)
	}
	at, err := purego.Dlopen(frameworkAudioToolbox, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, unsupported("open AudioToolbox: %v", err)
	}
	var api darwinAPI
	bind := func(lib uintptr, fptr any, name string) error {
		sym, err := purego.Dlsym(lib, name)
		if err != nil {
			return unsupported("symbol %s: %v", name, err)
		}
		purego.RegisterFunc(fptr, sym)
		return nil
	}
	for _, b := range []struct {
		lib  uintptr
		fptr any
		name string
	}{
		{cf, &api.cfURLFromFS, "CFURLCreateFromFileSystemRepresentation"},
		{cf, &api.cfRelease, "CFRelease"},
		{at, &api.extOpenURL, "ExtAudioFileOpenURL"},
		{at, &api.extWrapAudioID, "ExtAudioFileWrapAudioFileID"},
		{at, &api.extGetProp, "ExtAudioFileGetProperty"},
		{at, &api.extSetProp, "ExtAudioFileSetProperty"},
		{at, &api.extRead, "ExtAudioFileRead"},
		{at, &api.extSeek, "ExtAudioFileSeek"},
		{at, &api.extDispose, "ExtAudioFileDispose"},
		{at, &api.afOpenCallbacks, "AudioFileOpenWithCallbacks"},
		{at, &api.afClose, "AudioFileClose"},
	} {
		if err := bind(b.lib, b.fptr, b.name); err != nil {
			return nil, err
		}
	}
	return &api, nil
})

type callbackStream struct {
	mu   sync.Mutex
	rs   io.ReadSeeker
	base int64
	size int64
	err  error // first I/O error from rs
}

func (s *callbackStream) takeErr() error {
	s.mu.Lock()
	err := s.err
	s.err = nil
	s.mu.Unlock()
	return err
}

var (
	atReadProc    = sync.OnceValue(func() uintptr { return purego.NewCallback(onATRead) })
	atGetSizeProc = sync.OnceValue(func() uintptr { return purego.NewCallback(onATGetSize) })
)

var atStreamTable = struct {
	mu   sync.RWMutex
	next uintptr
	m    map[uintptr]*callbackStream
}{
	m: make(map[uintptr]*callbackStream),
}

func registerATStream(s *callbackStream) uintptr {
	atStreamTable.mu.Lock()
	defer atStreamTable.mu.Unlock()
	atStreamTable.next++
	h := atStreamTable.next
	atStreamTable.m[h] = s
	return h
}

func unregisterATStream(h uintptr) {
	if h == 0 {
		return
	}
	atStreamTable.mu.Lock()
	delete(atStreamTable.m, h)
	atStreamTable.mu.Unlock()
}

func lookupATStream(h uintptr) *callbackStream {
	atStreamTable.mu.RLock()
	s := atStreamTable.m[h]
	atStreamTable.mu.RUnlock()
	return s
}

func onATRead(handle uintptr, pos int64, req uint32, buf unsafe.Pointer, actual *uint32) int32 {
	s := lookupATStream(handle)
	if s == nil || pos < 0 {
		*actual = 0
		return atErrReadFailed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if pos >= s.size || req == 0 {
		*actual = 0
		return 0
	}
	if _, err := s.rs.Seek(s.base+pos, io.SeekStart); err != nil {
		if s.err == nil {
			s.err = err
		}
		*actual = 0
		return atErrReadFailed
	}
	want := int(min(int64(req), s.size-pos))
	dst := unsafe.Slice((*byte)(buf), want)
	total := 0
	for total < want {
		n, err := s.rs.Read(dst[total:])
		total += n
		if err == io.EOF {
			break
		}
		if err != nil {
			if s.err == nil {
				s.err = err
			}
			*actual = uint32(total)
			return atErrReadFailed
		}
		if n == 0 {
			break
		}
	}
	*actual = uint32(total)
	return 0
}

func onATGetSize(handle uintptr) int64 {
	s := lookupATStream(handle)
	if s == nil {
		return 0
	}
	return s.size
}

func audioFileTypeHint(ext string) uint32 {
	switch ext {
	case "m4a", "m4r", "alac":
		return 'm'<<24 | '4'<<16 | 'a'<<8 | 'f'
	case "m4b":
		return 'm'<<24 | '4'<<16 | 'b'<<8 | 'f'
	case "mp4":
		return 'm'<<24 | 'p'<<16 | '4'<<8 | 'f'
	case "aac", "adts":
		return 'a'<<24 | 'd'<<16 | 't'<<8 | 's'
	case "mp3":
		return 'M'<<24 | 'P'<<16 | 'G'<<8 | '3'
	case "mp2":
		return 'M'<<24 | 'P'<<16 | 'G'<<8 | '2'
	case "mp1":
		return 'M'<<24 | 'P'<<16 | 'G'<<8 | '1'
	case "flac":
		return 'f'<<24 | 'l'<<16 | 'a'<<8 | 'c'
	case "ogg", "oga", "opus":
		return 'O'<<24 | 'g'<<16 | 'g'<<8 | 'f'
	case "wav", "wave":
		return 'W'<<24 | 'A'<<16 | 'V'<<8 | 'E'
	case "aiff", "aif":
		return 'A'<<24 | 'I'<<16 | 'F'<<8 | 'F'
	case "aifc":
		return 'A'<<24 | 'I'<<16 | 'F'<<8 | 'C'
	case "caf", "caff":
		return 'c'<<24 | 'a'<<16 | 'f'<<8 | 'f'
	case "ac3":
		return 'a'<<24 | 'c'<<16 | '-'<<8 | '3'
	case "eac3", "ec3":
		return 'e'<<24 | 'c'<<16 | '-'<<8 | '3'
	}
	return 0
}

type darwinDecoder struct {
	mu     sync.Mutex
	api    *darwinAPI
	ext    uintptr
	af     uintptr
	handle uintptr
	stream *callbackStream
	fmt    ggau.Format
	total  int64 // -1 if unknown
	closed bool
}

func openPlatformFile(path string, _ options) (decoderBackend, error) {
	api, err := loadDarwinAPI()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("native: %w", err)
	}
	b := []byte(path)
	url := api.cfURLFromFS(0, &b[0], len(b), false)
	if url == 0 {
		return nil, invalid("invalid path %q", path)
	}
	defer api.cfRelease(url)

	var ext uintptr
	if st := api.extOpenURL(url, &ext); st != 0 {
		return nil, darwinErr("ExtAudioFileOpenURL", st)
	}
	return initDarwinDecoder(api, ext, 0, 0, nil)
}

func openPlatformReader(r io.Reader, cfg options) (decoderBackend, error) {
	api, err := loadDarwinAPI()
	if err != nil {
		return nil, err
	}

	var cs *callbackStream
	var head [64]byte
	var headLen int

	if rs, ok := r.(io.ReadSeeker); ok {
		if base, err := rs.Seek(0, io.SeekCurrent); err == nil {
			if end, err := rs.Seek(0, io.SeekEnd); err == nil && end >= base {
				if _, err := rs.Seek(base, io.SeekStart); err != nil {
					return nil, fmt.Errorf("native: restore seek position: %w", err)
				}
				if end == base {
					return nil, invalid("empty stream")
				}
				headLen, _ = io.ReadFull(rs, head[:min(int64(len(head)), end-base)])
				if _, err := rs.Seek(base, io.SeekStart); err != nil {
					return nil, fmt.Errorf("native: restore seek position: %w", err)
				}
				cs = &callbackStream{rs: rs, base: base, size: end - base}
			}
		}
	}
	if cs == nil {
		data, err := readBounded(r, maxStreamBytes)
		if err != nil {
			return nil, err
		}
		headLen = copy(head[:], data)
		cs = &callbackStream{rs: bytes.NewReader(data), base: 0, size: int64(len(data))}
	}

	hintExt := cfg.hint
	if hintExt == "" {
		hintExt = sniffExt(head[:headLen])
	}
	hint := audioFileTypeHint(hintExt)

	handle := registerATStream(cs)
	runtime.LockOSThread()
	var af uintptr
	st := api.afOpenCallbacks(handle, atReadProc(), 0, atGetSizeProc(), 0, hint, &af)
	if st != 0 && hint != 0 {
		// Retry without hint in case extension/sniff disagreed with the container.
		st = api.afOpenCallbacks(handle, atReadProc(), 0, atGetSizeProc(), 0, 0, &af)
	}
	if st != 0 {
		runtime.UnlockOSThread()
		unregisterATStream(handle)
		if ioErr := cs.takeErr(); ioErr != nil {
			return nil, fmt.Errorf("native: read stream: %w", ioErr)
		}
		return nil, darwinErr("AudioFileOpenWithCallbacks", st)
	}

	var ext uintptr
	st = api.extWrapAudioID(af, false, &ext)
	runtime.UnlockOSThread()
	if st != 0 {
		api.afClose(af)
		unregisterATStream(handle)
		if ioErr := cs.takeErr(); ioErr != nil {
			return nil, fmt.Errorf("native: read stream: %w", ioErr)
		}
		return nil, darwinErr("ExtAudioFileWrapAudioFileID", st)
	}
	return initDarwinDecoder(api, ext, af, handle, cs)
}

func initDarwinDecoder(api *darwinAPI, ext, af, handle uintptr, cs *callbackStream) (decoderBackend, error) {
	disposeAll := func() {
		if ext != 0 {
			api.extDispose(ext)
		}
		if af != 0 {
			api.afClose(af)
		}
		unregisterATStream(handle)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var fileFmt atStreamDesc
	sz := uint32(unsafe.Sizeof(fileFmt))
	if st := api.extGetProp(ext, extPropFileDataFormat, &sz, unsafe.Pointer(&fileFmt)); st != 0 {
		disposeAll()
		return nil, darwinErr("get file format", st)
	}
	rate := int(math.Round(fileFmt.rate))
	inCh := int(fileFmt.channels)
	if rate <= 0 || rate > maxRate || inCh < 1 {
		disposeAll()
		return nil, unsupported("file format %d Hz, %d channels", rate, inCh)
	}
	outCh := min(inCh, 2)

	var totalFrames int64 = -1
	var lenProp int64
	sz = uint32(unsafe.Sizeof(lenProp))
	if api.extGetProp(ext, extPropFileLengthFrames, &sz, unsafe.Pointer(&lenProp)) == 0 && lenProp >= 0 {
		totalFrames = lenProp
	}

	clientFmt := atStreamDesc{
		rate:            float64(rate),
		id:              atFormatLinearPCM,
		flags:           atFlagFloat | atFlagPacked,
		bytesPerPacket:  uint32(4 * outCh),
		framesPerPacket: 1,
		bytesPerFrame:   uint32(4 * outCh),
		channels:        uint32(outCh),
		bitsPerChannel:  32,
	}
	if st := api.extSetProp(ext, extPropClientDataFormat, uint32(unsafe.Sizeof(clientFmt)), unsafe.Pointer(&clientFmt)); st != 0 {
		disposeAll()
		return nil, darwinErr("set client PCM format", st)
	}

	return &darwinDecoder{
		api:    api,
		ext:    ext,
		af:     af,
		handle: handle,
		stream: cs,
		fmt:    ggau.Format{SampleRate: rate, Channels: outCh},
		total:  totalFrames,
	}, nil
}

func (d *darwinDecoder) format() ggau.Format   { return d.fmt }
func (d *darwinDecoder) frames() (int64, bool) { return max(0, d.total), d.total >= 0 }
func (d *darwinDecoder) canSeek() bool         { return true }

func (d *darwinDecoder) read(ctx context.Context, dst []float32) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, ggau.ErrClosed
	}
	ch := d.fmt.Channels
	// Cap frames per AudioToolbox call to prevent uint32 byte-size overflow and
	// allow prompt context cancellation between chunks.
	const maxChunkFrames = 1 << 16
	wantFrames := min(len(dst)/ch, maxChunkFrames)
	if wantFrames == 0 {
		return 0, nil
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&dst[0])

	n := uint32(wantFrames)
	abl := atBufferList{
		n: 1,
		buf: atBuffer{
			channels: uint32(ch),
			size:     uint32(wantFrames * ch * 4),
			data:     unsafe.Pointer(&dst[0]),
		},
	}
	if st := d.api.extRead(d.ext, &n, &abl); st != 0 {
		if d.stream != nil {
			if ioErr := d.stream.takeErr(); ioErr != nil {
				return 0, fmt.Errorf("native: read stream: %w", ioErr)
			}
		}
		return 0, darwinErr("ExtAudioFileRead", st)
	}
	if d.stream != nil {
		if ioErr := d.stream.takeErr(); ioErr != nil {
			return int(n), fmt.Errorf("native: read stream: %w", ioErr)
		}
	}
	if n == 0 {
		return 0, io.EOF
	}
	return int(n), nil
}

func (d *darwinDecoder) seek(frame int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ggau.ErrClosed
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if st := d.api.extSeek(d.ext, frame); st != 0 {
		return darwinErr("ExtAudioFileSeek", st)
	}
	return nil
}

func (d *darwinDecoder) close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	if d.ext != 0 {
		d.api.extDispose(d.ext)
		d.ext = 0
	}
	if d.af != 0 {
		d.api.afClose(d.af)
		d.af = 0
	}
	if d.handle != 0 {
		unregisterATStream(d.handle)
		d.handle = 0
	}
	return nil
}

func darwinErr(call string, status int32) error {
	b := []byte{byte(status >> 24), byte(status >> 16), byte(status >> 8), byte(status)}
	printable := true
	for _, c := range b {
		if c < ' ' || c > '~' {
			printable = false
			break
		}
	}
	msg := fmt.Sprintf("status %d", status)
	if printable {
		msg = fmt.Sprintf("status '%s'", b)
	}
	switch status {
	case atErrUnsupportedFileType, atErrUnsupportedDataFmt:
		return fmt.Errorf("native: AudioToolbox %s (%s): %w", call, msg, ErrUnsupported)
	case atErrFileNotFound:
		return fmt.Errorf("native: AudioToolbox %s (%s): %w", call, msg, os.ErrNotExist)
	}
	return fmt.Errorf("native: AudioToolbox %s (%s): %w", call, msg, ErrInvalid)
}
