//go:build windows

package native

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"structs"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
)

const (
	mfVersion     = 0x00020070
	mfStartupLite = 0x00000001

	mfStreamFirstAudio  = 0xFFFFFFFD
	mfStreamAll         = 0xFFFFFFFE
	mfStreamMediaSource = 0xFFFFFFFF

	mfFlagEndOfStream        = 0x00000002
	mfFlagCurrentTypeChanged = 0x00000020

	vtUI4 = 19
	vtI8  = 20
	vtUI8 = 21

	mfMediaSourceCanSeek = 0x00000002

	mfErrInvalidRequest        = 0xC00D36B2
	mfErrUnsupportedByteStream = 0xC00D36C4
	mfErrInvalidMediaType      = 0xC00D36B4
	mfErrNoAudioStream         = 0xC00D36B3
	mfErrTopoCodecNotFound     = 0xC00D5212

	winErrFileNotFound = 0x80070002
	winErrPathNotFound = 0x80070003

	maxEmptyReadTicks = 64
)

var (
	ole32DLL                  = windows.NewLazySystemDLL("ole32.dll")
	procPropVariantClear      = ole32DLL.NewProc("PropVariantClear")
	procCreateStreamOnHGlobal = ole32DLL.NewProc("CreateStreamOnHGlobal")

	mfplatDLL                        = windows.NewLazySystemDLL("mfplat.dll")
	procMFStartup                    = mfplatDLL.NewProc("MFStartup")
	procMFShutdown                   = mfplatDLL.NewProc("MFShutdown")
	procMFCreateMediaType            = mfplatDLL.NewProc("MFCreateMediaType")
	procMFCreateMFByteStreamOnStream = mfplatDLL.NewProc("MFCreateMFByteStreamOnStream")

	mfreadwriteDLL                         = windows.NewLazySystemDLL("mfreadwrite.dll")
	procMFCreateSourceReaderFromURL        = mfreadwriteDLL.NewProc("MFCreateSourceReaderFromURL")
	procMFCreateSourceReaderFromByteStream = mfreadwriteDLL.NewProc("MFCreateSourceReaderFromByteStream")
)

var (
	guidNull         = windows.GUID{}
	iidIMFAttributes = windows.GUID{Data1: 0x2cd2d921, Data2: 0xc447, Data3: 0x44a7, Data4: [8]byte{0xa1, 0x3c, 0x4a, 0xda, 0xbf, 0xc2, 0x47, 0xe3}}

	mfMTMajorType          = windows.GUID{Data1: 0x48eba18e, Data2: 0xf8c9, Data3: 0x4687, Data4: [8]byte{0xbf, 0x11, 0x0a, 0x74, 0xc9, 0xf9, 0x6a, 0x8f}}
	mfMTSubtype            = windows.GUID{Data1: 0xf7e34c9a, Data2: 0x42e8, Data3: 0x4714, Data4: [8]byte{0xb7, 0x4b, 0xcb, 0x29, 0xd7, 0x2c, 0x35, 0xe5}}
	mfMediaTypeAudio       = windows.GUID{Data1: 0x73647561, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	mfAudioFormatPCM       = windows.GUID{Data1: 0x00000001, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	mfAudioFormatFloat     = windows.GUID{Data1: 0x00000003, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	mfMTAudioNumChannels   = windows.GUID{Data1: 0x37e48bf5, Data2: 0x645e, Data3: 0x4c5b, Data4: [8]byte{0x89, 0xde, 0xad, 0xa9, 0xe2, 0x9b, 0x69, 0x6a}}
	mfMTAudioSamplesPerSec = windows.GUID{Data1: 0x5faeeae7, Data2: 0x0290, Data3: 0x4c31, Data4: [8]byte{0x9e, 0x8a, 0xc5, 0x34, 0xf6, 0x8d, 0x9d, 0xba}}
	mfMTAudioBitsPerSample = windows.GUID{Data1: 0xf2deb57f, Data2: 0x40fa, Data3: 0x4764, Data4: [8]byte{0xaa, 0x33, 0xed, 0x4f, 0x2d, 0x1f, 0xf6, 0x69}}
	mfPDDuration           = windows.GUID{Data1: 0x6c990d33, Data2: 0xbb8e, Data3: 0x477a, Data4: [8]byte{0x85, 0x98, 0x0d, 0x5d, 0x96, 0xfc, 0xd8, 0x8a}}
	mfByteStreamOriginName = windows.GUID{Data1: 0xfc358288, Data2: 0x3cb6, Data3: 0x460c, Data4: [8]byte{0xa4, 0x24, 0xb6, 0x68, 0x12, 0x60, 0x37, 0x5a}}
	mfSourceReaderChars    = windows.GUID{Data1: 0x6d23f5c8, Data2: 0xc5d7, Data3: 0x4a9b, Data4: [8]byte{0x99, 0x71, 0x5d, 0x11, 0xf8, 0xbc, 0xa8, 0x80}}
)

type propVariant struct {
	_        structs.HostLayout
	vt       uint16
	reserved [3]uint16
	value    [2]uintptr
}

func (p *propVariant) setInt64(v int64) {
	p.vt = vtI8
	*(*int64)(unsafe.Pointer(&p.value[0])) = v
}

func (p *propVariant) uint32Val() (uint32, bool) {
	if p.vt != vtUI4 {
		return 0, false
	}
	return *(*uint32)(unsafe.Pointer(&p.value[0])), true
}

func (p *propVariant) uint64Val() (uint64, bool) {
	switch p.vt {
	case vtUI8:
		return *(*uint64)(unsafe.Pointer(&p.value[0])), true
	case vtI8:
		v := *(*int64)(unsafe.Pointer(&p.value[0]))
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	default:
		return 0, false
	}
}

func (p *propVariant) clear() {
	procPropVariantClear.Call(uintptr(unsafe.Pointer(p)))
}

type iUnknownVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
}

type imfAttributesVtbl struct {
	iUnknownVtbl
	GetItem            uintptr
	GetItemType        uintptr
	CompareItem        uintptr
	Compare            uintptr
	GetUINT32          uintptr
	GetUINT64          uintptr
	GetDouble          uintptr
	GetGUID            uintptr
	GetStringLength    uintptr
	GetString          uintptr
	GetAllocatedString uintptr
	GetBlobSize        uintptr
	GetBlob            uintptr
	GetAllocatedBlob   uintptr
	GetUnknown         uintptr
	SetItem            uintptr
	DeleteItem         uintptr
	DeleteAllItems     uintptr
	SetUINT32          uintptr
	SetUINT64          uintptr
	SetDouble          uintptr
	SetGUID            uintptr
	SetString          uintptr
	SetBlob            uintptr
	SetUnknown         uintptr
	LockStore          uintptr
	UnlockStore        uintptr
	GetCount           uintptr
	GetItemByIndex     uintptr
	CopyAllItems       uintptr
}

type imfSampleVtbl struct {
	imfAttributesVtbl
	GetSampleFlags            uintptr
	SetSampleFlags            uintptr
	GetSampleTime             uintptr
	SetSampleTime             uintptr
	GetSampleDuration         uintptr
	SetSampleDuration         uintptr
	GetBufferCount            uintptr
	GetBufferByIndex          uintptr
	ConvertToContiguousBuffer uintptr
	AddBuffer                 uintptr
	RemoveBufferByIndex       uintptr
	RemoveAllBuffers          uintptr
	GetTotalLength            uintptr
	CopyToBuffer              uintptr
}

type imfMediaBufferVtbl struct {
	iUnknownVtbl
	Lock             uintptr
	Unlock           uintptr
	GetCurrentLength uintptr
	SetCurrentLength uintptr
	GetMaxLength     uintptr
}

type imfSourceReaderVtbl struct {
	iUnknownVtbl
	GetStreamSelection       uintptr
	SetStreamSelection       uintptr
	GetNativeMediaType       uintptr
	GetCurrentMediaType      uintptr
	SetCurrentMediaType      uintptr
	SetCurrentPosition       uintptr
	ReadSample               uintptr
	Flush                    uintptr
	GetServiceForStream      uintptr
	GetPresentationAttribute uintptr
}

type iStreamVtbl struct {
	iUnknownVtbl
	Read  uintptr
	Write uintptr
	Seek  uintptr
}

type (
	imfUnknown      struct{ vtbl *iUnknownVtbl }
	iStream         struct{ vtbl *iStreamVtbl }
	imfAttributes   struct{ vtbl *imfAttributesVtbl }
	imfMediaType    struct{ vtbl *imfAttributesVtbl }
	imfSample       struct{ vtbl *imfSampleVtbl }
	imfMediaBuffer  struct{ vtbl *imfMediaBufferVtbl }
	imfSourceReader struct{ vtbl *imfSourceReaderVtbl }
)

func mfRelease[T any](p **T) {
	if *p == nil {
		return
	}
	u := (*imfUnknown)(unsafe.Pointer(*p))
	syscall.SyscallN(u.vtbl.Release, uintptr(unsafe.Pointer(u)))
	*p = nil
}

func mfErr(call string, hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	code := uint32(hr)
	switch code {
	case winErrFileNotFound, winErrPathNotFound:
		return fmt.Errorf("native: Media Foundation %s (HRESULT 0x%08X): %w", call, code, os.ErrNotExist)
	case mfErrUnsupportedByteStream, mfErrInvalidMediaType, mfErrTopoCodecNotFound:
		return fmt.Errorf("native: Media Foundation %s (HRESULT 0x%08X): %w", call, code, ErrUnsupported)
	case mfErrNoAudioStream:
		return fmt.Errorf("native: Media Foundation %s (HRESULT 0x%08X): %w", call, code, ErrInvalid)
	}
	return fmt.Errorf("native: Media Foundation %s (HRESULT 0x%08X): %w", call, code, ErrInvalid)
}

func (a *imfAttributes) setGUID(key, val *windows.GUID) error {
	r, _, _ := syscall.SyscallN(a.vtbl.SetGUID, uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(val)))
	return mfErr("IMFAttributes::SetGUID", r)
}

func (a *imfAttributes) setUINT32(key *windows.GUID, val uint32) error {
	r, _, _ := syscall.SyscallN(a.vtbl.SetUINT32, uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(key)), uintptr(val))
	return mfErr("IMFAttributes::SetUINT32", r)
}

func (a *imfAttributes) setString(key *windows.GUID, val string) error {
	p, err := windows.UTF16PtrFromString(val)
	if err != nil {
		return err
	}
	r, _, _ := syscall.SyscallN(a.vtbl.SetString, uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(p)))
	return mfErr("IMFAttributes::SetString", r)
}

func (a *imfAttributes) getUINT32(key *windows.GUID) (uint32, error) {
	var v uint32
	r, _, _ := syscall.SyscallN(a.vtbl.GetUINT32, uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&v)))
	return v, mfErr("IMFAttributes::GetUINT32", r)
}

func (a *imfAttributes) getGUID(key *windows.GUID) (windows.GUID, error) {
	var v windows.GUID
	r, _, _ := syscall.SyscallN(a.vtbl.GetGUID, uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&v)))
	return v, mfErr("IMFAttributes::GetGUID", r)
}

func (sr *imfSourceReader) setStreamSelection(stream uint32, selected bool) error {
	var sel uintptr
	if selected {
		sel = 1
	}
	r, _, _ := syscall.SyscallN(sr.vtbl.SetStreamSelection, uintptr(unsafe.Pointer(sr)), uintptr(stream), sel)
	return mfErr("IMFSourceReader::SetStreamSelection", r)
}

func (sr *imfSourceReader) setCurrentMediaType(stream uint32, mt *imfMediaType) error {
	r, _, _ := syscall.SyscallN(sr.vtbl.SetCurrentMediaType, uintptr(unsafe.Pointer(sr)), uintptr(stream), 0, uintptr(unsafe.Pointer(mt)))
	return mfErr("IMFSourceReader::SetCurrentMediaType", r)
}

func (sr *imfSourceReader) getCurrentMediaType(stream uint32) (*imfMediaType, error) {
	var mt *imfMediaType
	r, _, _ := syscall.SyscallN(sr.vtbl.GetCurrentMediaType, uintptr(unsafe.Pointer(sr)), uintptr(stream), uintptr(unsafe.Pointer(&mt)))
	return mt, mfErr("IMFSourceReader::GetCurrentMediaType", r)
}

func (sr *imfSourceReader) flush(stream uint32) error {
	r, _, _ := syscall.SyscallN(sr.vtbl.Flush, uintptr(unsafe.Pointer(sr)), uintptr(stream))
	return mfErr("IMFSourceReader::Flush", r)
}

func (sr *imfSourceReader) setCurrentPosition(hns int64) error {
	var pv propVariant
	pv.setInt64(hns)
	r, _, _ := syscall.SyscallN(sr.vtbl.SetCurrentPosition, uintptr(unsafe.Pointer(sr)),
		uintptr(unsafe.Pointer(&guidNull)), uintptr(unsafe.Pointer(&pv)))
	if uint32(r) == mfErrInvalidRequest {
		return unsupported("Media Foundation source cannot seek")
	}
	return mfErr("IMFSourceReader::SetCurrentPosition", r)
}

func (sr *imfSourceReader) readSample() (flags uint32, tsHns int64, sample *imfSample, err error) {
	var actualIdx uint32
	r, _, _ := syscall.SyscallN(sr.vtbl.ReadSample, uintptr(unsafe.Pointer(sr)),
		uintptr(mfStreamFirstAudio), 0,
		uintptr(unsafe.Pointer(&actualIdx)),
		uintptr(unsafe.Pointer(&flags)),
		uintptr(unsafe.Pointer(&tsHns)),
		uintptr(unsafe.Pointer(&sample)))
	return flags, tsHns, sample, mfErr("IMFSourceReader::ReadSample", r)
}

func (sr *imfSourceReader) getPresentationAttribute(stream uint32, key *windows.GUID) (propVariant, error) {
	var pv propVariant
	r, _, _ := syscall.SyscallN(sr.vtbl.GetPresentationAttribute, uintptr(unsafe.Pointer(sr)),
		uintptr(stream), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&pv)))
	return pv, mfErr("IMFSourceReader::GetPresentationAttribute", r)
}

func (s *imfSample) contiguousBuffer() (*imfMediaBuffer, error) {
	var b *imfMediaBuffer
	r, _, _ := syscall.SyscallN(s.vtbl.ConvertToContiguousBuffer, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(&b)))
	return b, mfErr("IMFSample::ConvertToContiguousBuffer", r)
}

func (b *imfMediaBuffer) lock() ([]byte, error) {
	var ptr *byte
	var maxLen, curLen uint32
	r, _, _ := syscall.SyscallN(b.vtbl.Lock, uintptr(unsafe.Pointer(b)),
		uintptr(unsafe.Pointer(&ptr)), uintptr(unsafe.Pointer(&maxLen)), uintptr(unsafe.Pointer(&curLen)))
	if err := mfErr("IMFMediaBuffer::Lock", r); err != nil {
		return nil, err
	}
	if ptr == nil || curLen == 0 {
		return nil, nil
	}
	return unsafe.Slice(ptr, curLen), nil
}

func (b *imfMediaBuffer) unlock() {
	syscall.SyscallN(b.vtbl.Unlock, uintptr(unsafe.Pointer(b)))
}

type mfCmd struct {
	fn   func() error
	done chan error
}

type winDecoder struct {
	sr        *imfSourceReader
	fmt       ggau.Format
	inCh      int
	isFloat   bool
	seekOK    bool
	mix       [][2]float32
	total     int64 // -1 if unknown
	pending   []float32
	rawFloat  []float32
	seeking   bool
	seekFrame int64
	atEOF     bool

	cmds      chan mfCmd
	stop      chan struct{}
	exited    chan struct{}
	closeOnce sync.Once
}

func (s *iStream) writeAll(data []byte) error {
	for len(data) > 0 {
		var written uint32
		r, _, _ := syscall.SyscallN(s.vtbl.Write, uintptr(unsafe.Pointer(s)),
			uintptr(unsafe.Pointer(&data[0])), uintptr(uint32(len(data))), uintptr(unsafe.Pointer(&written)))
		if err := mfErr("IStream::Write", r); err != nil {
			return err
		}
		if written == 0 {
			return invalid("short IStream write")
		}
		data = data[written:]
	}
	return nil
}

func (s *iStream) seekStart() error {
	var r uintptr
	if unsafe.Sizeof(uintptr(0)) == 4 {
		// LARGE_INTEGER dlibMove = 0 takes two 32-bit slots on 386.
		r, _, _ = syscall.SyscallN(s.vtbl.Seek, uintptr(unsafe.Pointer(s)), 0, 0, 0, 0)
	} else {
		r, _, _ = syscall.SyscallN(s.vtbl.Seek, uintptr(unsafe.Pointer(s)), 0, 0, 0)
	}
	return mfErr("IStream::Seek", r)
}

func checkMFReady() error {
	for _, dll := range []*windows.LazyDLL{ole32DLL, mfplatDLL, mfreadwriteDLL} {
		if err := dll.Load(); err != nil {
			return unsupported("Windows Media Foundation is unavailable: %v", err)
		}
	}
	return nil
}

func openPlatformFile(path string, _ options) (decoderBackend, error) {
	if err := checkMFReady(); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, invalid("path is a directory")
	}
	return startWinDecoder(func() (*imfSourceReader, error) {
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return nil, invalid("invalid path: %v", err)
		}
		var sr *imfSourceReader
		r, _, _ := procMFCreateSourceReaderFromURL.Call(uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(&sr)))
		return sr, mfErr("MFCreateSourceReaderFromURL", r)
	})
}

func openPlatformReader(r io.Reader, cfg options) (decoderBackend, error) {
	if err := checkMFReady(); err != nil {
		return nil, err
	}
	data, err := readBounded(r, maxStreamBytes)
	if err != nil {
		return nil, err
	}
	ext := cfg.hint
	if ext == "" {
		ext = sniffExt(data)
	}
	return startWinDecoder(func() (*imfSourceReader, error) {
		var istm *iStream
		hr, _, _ := procCreateStreamOnHGlobal.Call(0, 1, uintptr(unsafe.Pointer(&istm)))
		if err := mfErr("CreateStreamOnHGlobal", hr); err != nil {
			return nil, err
		}
		if err := istm.writeAll(data); err != nil {
			mfRelease(&istm)
			return nil, err
		}
		if err := istm.seekStart(); err != nil {
			mfRelease(&istm)
			return nil, err
		}
		var bs *imfUnknown
		hr, _, _ = procMFCreateMFByteStreamOnStream.Call(uintptr(unsafe.Pointer(istm)), uintptr(unsafe.Pointer(&bs)))
		mfRelease(&istm)
		if err := mfErr("MFCreateMFByteStreamOnStream", hr); err != nil {
			return nil, err
		}
		defer mfRelease(&bs)

		if ext != "" {
			var attrs *imfAttributes
			qr, _, _ := syscall.SyscallN(bs.vtbl.QueryInterface, uintptr(unsafe.Pointer(bs)),
				uintptr(unsafe.Pointer(&iidIMFAttributes)), uintptr(unsafe.Pointer(&attrs)))
			if int32(qr) >= 0 && attrs != nil {
				_ = attrs.setString(&mfByteStreamOriginName, "audio."+ext)
				mfRelease(&attrs)
			}
		}

		var sr *imfSourceReader
		hr, _, _ = procMFCreateSourceReaderFromByteStream.Call(uintptr(unsafe.Pointer(bs)), 0, uintptr(unsafe.Pointer(&sr)))
		return sr, mfErr("MFCreateSourceReaderFromByteStream", hr)
	})
}

func startWinDecoder(openSR func() (*imfSourceReader, error)) (decoderBackend, error) {
	d := &winDecoder{
		total:  -1,
		cmds:   make(chan mfCmd),
		stop:   make(chan struct{}),
		exited: make(chan struct{}),
	}
	ready := make(chan error, 1)
	go d.runThread(openSR, ready)
	if err := <-ready; err != nil {
		<-d.exited
		return nil, err
	}
	return d, nil
}

func (d *winDecoder) runThread(openSR func() (*imfSourceReader, error), ready chan<- error) {
	defer close(d.exited)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	comErr := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	uninitCOM := false
	switch {
	case comErr == nil, errors.Is(comErr, syscall.Errno(windows.S_FALSE)):
		uninitCOM = true
	case errors.Is(comErr, syscall.Errno(windows.RPC_E_CHANGED_MODE)):
	default:
		ready <- fmt.Errorf("native: CoInitializeEx: %w", comErr)
		return
	}
	if uninitCOM {
		defer windows.CoUninitialize()
	}

	hr, _, _ := procMFStartup.Call(mfVersion, mfStartupLite)
	if err := mfErr("MFStartup", hr); err != nil {
		ready <- err
		return
	}
	defer procMFShutdown.Call()

	sr, err := openSR()
	if err != nil {
		ready <- err
		return
	}
	d.sr = sr
	defer mfRelease(&d.sr)

	if err := d.configure(); err != nil {
		ready <- err
		return
	}
	ready <- nil

	for {
		select {
		case <-d.stop:
			return
		case cmd := <-d.cmds:
			cmd.done <- cmd.fn()
		}
	}
}

func (d *winDecoder) configure() error {
	_ = d.sr.setStreamSelection(mfStreamAll, false)
	if err := d.sr.setStreamSelection(mfStreamFirstAudio, true); err != nil {
		return err
	}

	// Ask Media Foundation to decode to 32-bit float PCM; fall back to 16-bit PCM.
	if err := d.requestPCM(true); err == nil {
		d.isFloat = true
	} else if err := d.requestPCM(false); err == nil {
		d.isFloat = false
	} else {
		return err
	}

	if err := d.refreshFormat(true); err != nil {
		return err
	}

	if pv, err := d.sr.getPresentationAttribute(mfStreamMediaSource, &mfPDDuration); err == nil {
		if durHns, ok := pv.uint64Val(); ok && durHns > 0 {
			d.total = int64(math.Round(float64(durHns) * float64(d.fmt.SampleRate) / 1e7))
		}
		pv.clear()
	}
	d.seekOK = true
	if pv, err := d.sr.getPresentationAttribute(mfStreamMediaSource, &mfSourceReaderChars); err == nil {
		if chars, ok := pv.uint32Val(); ok {
			d.seekOK = chars&mfMediaSourceCanSeek != 0
		}
		pv.clear()
	}
	return nil
}

func (d *winDecoder) requestPCM(asFloat bool) error {
	var mt *imfMediaType
	hr, _, _ := procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&mt)))
	if err := mfErr("MFCreateMediaType", hr); err != nil {
		return err
	}
	defer mfRelease(&mt)
	attrs := (*imfAttributes)(unsafe.Pointer(mt))
	subtype := &mfAudioFormatPCM
	if asFloat {
		subtype = &mfAudioFormatFloat
	}
	if err := errors.Join(
		attrs.setGUID(&mfMTMajorType, &mfMediaTypeAudio),
		attrs.setGUID(&mfMTSubtype, subtype),
	); err != nil {
		return err
	}
	if !asFloat {
		if err := attrs.setUINT32(&mfMTAudioBitsPerSample, 16); err != nil {
			return err
		}
	}
	return d.sr.setCurrentMediaType(mfStreamFirstAudio, mt)
}

func (d *winDecoder) refreshFormat(initial bool) error {
	cur, err := d.sr.getCurrentMediaType(mfStreamFirstAudio)
	if err != nil {
		return err
	}
	defer mfRelease(&cur)
	attrs := (*imfAttributes)(unsafe.Pointer(cur))
	subtype, err := attrs.getGUID(&mfMTSubtype)
	if err != nil {
		return err
	}
	var isFloat bool
	switch subtype {
	case mfAudioFormatFloat:
		if bits, berr := attrs.getUINT32(&mfMTAudioBitsPerSample); berr == nil && bits != 32 {
			return unsupported("unsupported Media Foundation float sample width %d", bits)
		}
		isFloat = true
	case mfAudioFormatPCM:
		if bits, berr := attrs.getUINT32(&mfMTAudioBitsPerSample); berr == nil && bits != 16 {
			return unsupported("unsupported Media Foundation PCM sample width %d", bits)
		}
		isFloat = false
	default:
		return unsupported("unexpected Media Foundation output subtype")
	}
	rate, err := attrs.getUINT32(&mfMTAudioSamplesPerSec)
	if err != nil {
		return err
	}
	ch, err := attrs.getUINT32(&mfMTAudioNumChannels)
	if err != nil {
		return err
	}
	if rate == 0 || rate > maxRate || ch < 1 || ch > 8 {
		return unsupported("format %d Hz, %d channels", rate, ch)
	}
	outCh := min(int(ch), 2)
	newFmt := ggau.Format{SampleRate: int(rate), Channels: outCh}
	if !initial && newFmt != d.fmt {
		return unsupported("mid-stream format change from %d Hz/%d ch to %d Hz/%d ch",
			d.fmt.SampleRate, d.fmt.Channels, newFmt.SampleRate, newFmt.Channels)
	}
	d.inCh = int(ch)
	d.isFloat = isFloat
	d.fmt = newFmt
	d.mix = downmixMatrix(d.inCh)
	return nil
}

func (d *winDecoder) do(fn func() error) error {
	select {
	case <-d.stop:
		return ggau.ErrClosed
	default:
	}
	done := make(chan error, 1)
	select {
	case <-d.stop:
		return ggau.ErrClosed
	case d.cmds <- mfCmd{fn: fn, done: done}:
	}
	return <-done
}

func (d *winDecoder) format() ggau.Format   { return d.fmt }
func (d *winDecoder) frames() (int64, bool) { return max(0, d.total), d.total >= 0 }
func (d *winDecoder) canSeek() bool         { return d.seekOK }

func (d *winDecoder) read(ctx context.Context, dst []float32) (int, error) {
	var wrote int
	err := d.do(func() error {
		ch := d.fmt.Channels
		for len(dst) >= ch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(d.pending) > 0 {
				k := copy(dst, d.pending) / ch
				d.pending = d.pending[k*ch:]
				dst = dst[k*ch:]
				wrote += k
				continue
			}
			if d.atEOF {
				return io.EOF
			}
			if err := d.fillPending(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	return wrote, err
}

func (d *winDecoder) fillPending(ctx context.Context) error {
	emptyTicks := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		flags, tsHns, sample, err := d.sr.readSample()
		if err != nil {
			mfRelease(&sample)
			return err
		}
		if flags&mfFlagCurrentTypeChanged != 0 {
			if err := d.refreshFormat(false); err != nil {
				mfRelease(&sample)
				return err
			}
		}
		if sample == nil {
			if flags&mfFlagEndOfStream != 0 {
				d.atEOF = true
				return io.EOF
			}
			emptyTicks++
			if emptyTicks >= maxEmptyReadTicks {
				return invalid("Media Foundation produced no audio samples")
			}
			continue
		}
		emptyTicks = 0
		err = d.unpackSample(sample, tsHns)
		mfRelease(&sample)
		if err != nil {
			return err
		}
		if flags&mfFlagEndOfStream != 0 {
			d.atEOF = true
		}
		if len(d.pending) > 0 {
			return nil
		}
		if d.atEOF {
			return io.EOF
		}
	}
}

func (d *winDecoder) unpackSample(sample *imfSample, tsHns int64) error {
	buf, err := sample.contiguousBuffer()
	if err != nil {
		return err
	}
	defer mfRelease(&buf)
	raw, err := buf.lock()
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		buf.unlock()
		return nil
	}

	var frames int
	if d.isFloat {
		bytesPerFrame := d.inCh * 4
		frames = len(raw) / bytesPerFrame
		nSamples := frames * d.inCh
		if cap(d.rawFloat) < nSamples {
			d.rawFloat = make([]float32, nSamples)
		} else {
			d.rawFloat = d.rawFloat[:nSamples]
		}
		for i := range nSamples {
			d.rawFloat[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		}
	} else {
		bytesPerFrame := d.inCh * 2
		frames = len(raw) / bytesPerFrame
		nSamples := frames * d.inCh
		if cap(d.rawFloat) < nSamples {
			d.rawFloat = make([]float32, nSamples)
		} else {
			d.rawFloat = d.rawFloat[:nSamples]
		}
		mix.PCM16ToFloat32(d.rawFloat, raw[:frames*bytesPerFrame])
	}
	buf.unlock()

	if frames == 0 {
		return nil
	}

	// Discard leading frames before the seek target when Media Foundation seeks
	// to an earlier packet boundary.
	skipFrames := 0
	if d.seeking {
		sampleFrame := int64(math.Round(float64(tsHns) * float64(d.fmt.SampleRate) / 1e7))
		if sampleFrame+int64(frames) <= d.seekFrame {
			return nil
		}
		if sampleFrame < d.seekFrame {
			skipFrames = int(d.seekFrame - sampleFrame)
		}
		d.seeking = false
	}

	remFrames := frames - skipFrames
	if remFrames <= 0 {
		return nil
	}
	in := d.rawFloat[skipFrames*d.inCh : frames*d.inCh]
	outCh := d.fmt.Channels
	outSamples := remFrames * outCh
	if cap(d.pending) < outSamples {
		d.pending = make([]float32, outSamples)
	} else {
		d.pending = d.pending[:outSamples]
	}
	if d.mix == nil {
		copy(d.pending, in)
	} else {
		mixToStereo(d.pending, in, d.inCh, d.mix)
	}
	return nil
}

func (d *winDecoder) seek(frame int64) error {
	return d.do(func() error {
		rate := int64(d.fmt.SampleRate)
		sec, rem := frame/rate, frame%rate
		if sec > (math.MaxInt64-10_000_000)/10_000_000 {
			return io.EOF
		}
		hns := sec*10_000_000 + rem*10_000_000/rate
		if d.atEOF {
			_ = d.sr.flush(mfStreamFirstAudio)
		}
		if err := d.sr.setCurrentPosition(hns); err != nil {
			return err
		}
		d.pending = d.pending[:0]
		d.atEOF = false
		d.seeking = true
		d.seekFrame = frame
		return nil
	})
}

func (d *winDecoder) close() error {
	d.closeOnce.Do(func() {
		close(d.stop)
	})
	<-d.exited
	return nil
}
