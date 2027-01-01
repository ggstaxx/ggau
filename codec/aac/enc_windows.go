//go:build windows

package aac

import (
	"errors"
	"fmt"
	"runtime"
	"structs"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ggstaxx/ggau"
	"github.com/ggstaxx/ggau/internal/mix"
)

const (
	mfVersion      = 0x00020070
	mfStartupLite  = 0x00000001
	clsctxInproc   = 1
	regdbClassNone = 0x80040154

	mfErrNotAccepting  = 0xC00D36B5
	mfErrNeedMoreInput = 0xC00D6D72
	mfErrStreamChange  = 0xC00D6D61

	mftMsgCommandDrain         = 0x00000001
	mftMsgNotifyBeginStreaming = 0x10000000
	mftMsgNotifyEndOfStream    = 0x10000002
	mftMsgNotifyStartOfStream  = 0x10000003

	mftOutputProvidesSamples = 0x00000100

	// mfMinFrames is the minimum number of PCM frames fed before draining so
	// Windows' mfAACEnc.dll always flushes at least one compressed access unit.
	mfMinFrames = 2 * aacFrameSize
)

var (
	ole32DLL             = windows.NewLazySystemDLL("ole32.dll")
	procCoCreateInstance = ole32DLL.NewProc("CoCreateInstance")

	mfplatDLL                = windows.NewLazySystemDLL("mfplat.dll")
	procMFStartup            = mfplatDLL.NewProc("MFStartup")
	procMFShutdown           = mfplatDLL.NewProc("MFShutdown")
	procMFCreateMediaType    = mfplatDLL.NewProc("MFCreateMediaType")
	procMFCreateSample       = mfplatDLL.NewProc("MFCreateSample")
	procMFCreateMemoryBuffer = mfplatDLL.NewProc("MFCreateMemoryBuffer")
)

var (
	clsidAACMFTEncoder = windows.GUID{Data1: 0x93af0c51, Data2: 0x2275, Data3: 0x45d2, Data4: [8]byte{0xa3, 0x5b, 0xf2, 0xba, 0x21, 0xca, 0xed, 0x00}}
	iidIMFTransform    = windows.GUID{Data1: 0xbf94c121, Data2: 0x5b05, Data3: 0x4e6f, Data4: [8]byte{0x80, 0x00, 0xba, 0x59, 0x89, 0x61, 0x41, 0x4d}}

	mfMTMajorType           = windows.GUID{Data1: 0x48eba18e, Data2: 0xf8c9, Data3: 0x4687, Data4: [8]byte{0xbf, 0x11, 0x0a, 0x74, 0xc9, 0xf9, 0x6a, 0x8f}}
	mfMTSubtype             = windows.GUID{Data1: 0xf7e34c9a, Data2: 0x42e8, Data3: 0x4714, Data4: [8]byte{0xb7, 0x4b, 0xcb, 0x29, 0xd7, 0x2c, 0x35, 0xe5}}
	mfMediaTypeAudio        = windows.GUID{Data1: 0x73647561, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	mfAudioFormatPCM        = windows.GUID{Data1: 0x00000001, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	mfAudioFormatAAC        = windows.GUID{Data1: 0x00001610, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	mfMTAudioNumChannels    = windows.GUID{Data1: 0x37e48bf5, Data2: 0x645e, Data3: 0x4c5b, Data4: [8]byte{0x89, 0xde, 0xad, 0xa9, 0xe2, 0x9b, 0x69, 0x6a}}
	mfMTAudioSamplesPerSec  = windows.GUID{Data1: 0x5faeeae7, Data2: 0x0290, Data3: 0x4c31, Data4: [8]byte{0x9e, 0x8a, 0xc5, 0x34, 0xf6, 0x8d, 0x9d, 0xba}}
	mfMTAudioBitsPerSample  = windows.GUID{Data1: 0xf2deb57f, Data2: 0x40fa, Data3: 0x4764, Data4: [8]byte{0xaa, 0x33, 0xed, 0x4f, 0x2d, 0x1f, 0xf6, 0x69}}
	mfMTAudioBlockAlignment = windows.GUID{Data1: 0x322de230, Data2: 0x9eeb, Data3: 0x43bd, Data4: [8]byte{0xab, 0x7a, 0xff, 0x41, 0x22, 0x51, 0x54, 0x1d}}
	mfMTAudioAvgBytesPerSec = windows.GUID{Data1: 0x1aab75c8, Data2: 0xcfef, Data3: 0x451c, Data4: [8]byte{0xab, 0x95, 0xac, 0x03, 0x4b, 0x8e, 0x17, 0x31}}
	mfMTAACPayloadType      = windows.GUID{Data1: 0xbfbabe79, Data2: 0x7434, Data3: 0x4d1c, Data4: [8]byte{0x94, 0xf0, 0x72, 0xa3, 0xb9, 0xe1, 0x71, 0x88}}
	mfMTUserData            = windows.GUID{Data1: 0xb6bc765f, Data2: 0x4c3b, Data3: 0x40a4, Data4: [8]byte{0xbd, 0x51, 0x25, 0x35, 0xb6, 0x6f, 0xe0, 0x9d}}
)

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

type imfTransformVtbl struct {
	iUnknownVtbl
	GetStreamLimits           uintptr
	GetStreamCount            uintptr
	GetStreamIDs              uintptr
	GetInputStreamInfo        uintptr
	GetOutputStreamInfo       uintptr
	GetAttributes             uintptr
	GetInputStreamAttributes  uintptr
	GetOutputStreamAttributes uintptr
	DeleteInputStream         uintptr
	AddInputStreams           uintptr
	GetInputAvailableType     uintptr
	GetOutputAvailableType    uintptr
	SetInputType              uintptr
	SetOutputType             uintptr
	GetInputCurrentType       uintptr
	GetOutputCurrentType      uintptr
	GetInputStatus            uintptr
	GetOutputStatus           uintptr
	SetOutputBounds           uintptr
	ProcessEvent              uintptr
	ProcessMessage            uintptr
	ProcessInput              uintptr
	ProcessOutput             uintptr
}

type (
	imfUnknown     struct{ vtbl *iUnknownVtbl }
	imfMediaType   struct{ vtbl *imfAttributesVtbl }
	imfSample      struct{ vtbl *imfSampleVtbl }
	imfMediaBuffer struct{ vtbl *imfMediaBufferVtbl }
	imfTransform   struct{ vtbl *imfTransformVtbl }
)

type mftOutputStreamInfo struct {
	_         structs.HostLayout
	flags     uint32
	size      uint32
	alignment uint32
}

type mftOutputDataBuffer struct {
	_        structs.HostLayout
	streamID uint32
	sample   *imfSample
	status   uint32
	events   *imfUnknown
}

func mfRelease[T any](p **T) {
	if *p == nil {
		return
	}
	u := (*imfUnknown)(unsafe.Pointer(*p))
	syscall.SyscallN(u.vtbl.Release, uintptr(unsafe.Pointer(u)))
	*p = nil
}

func mfCheck(call string, hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	return fmt.Errorf("aac: Media Foundation %s: HRESULT 0x%08X", call, uint32(hr))
}

func (t *imfMediaType) setGUID(key, val *windows.GUID) error {
	r, _, _ := syscall.SyscallN(t.vtbl.SetGUID, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(val)))
	return mfCheck("IMFMediaType::SetGUID", r)
}

func (t *imfMediaType) setUINT32(key *windows.GUID, val uint32) error {
	r, _, _ := syscall.SyscallN(t.vtbl.SetUINT32, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(key)), uintptr(val))
	return mfCheck("IMFMediaType::SetUINT32", r)
}

func (t *imfMediaType) getBlob(key *windows.GUID) ([]byte, error) {
	var size uint32
	r, _, _ := syscall.SyscallN(t.vtbl.GetBlobSize, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&size)))
	if err := mfCheck("IMFMediaType::GetBlobSize", r); err != nil {
		return nil, err
	}
	if size == 0 {
		return nil, nil
	}
	buf := make([]byte, size)
	var got uint32
	r, _, _ = syscall.SyscallN(t.vtbl.GetBlob, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(key)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(size), uintptr(unsafe.Pointer(&got)))
	if err := mfCheck("IMFMediaType::GetBlob", r); err != nil {
		return nil, err
	}
	return buf[:got], nil
}

func (m *imfTransform) setInputType(mt *imfMediaType) error {
	r, _, _ := syscall.SyscallN(m.vtbl.SetInputType, uintptr(unsafe.Pointer(m)), 0, uintptr(unsafe.Pointer(mt)), 0)
	return mfCheck("IMFTransform::SetInputType", r)
}

func (m *imfTransform) setOutputType(mt *imfMediaType) error {
	r, _, _ := syscall.SyscallN(m.vtbl.SetOutputType, uintptr(unsafe.Pointer(m)), 0, uintptr(unsafe.Pointer(mt)), 0)
	return mfCheck("IMFTransform::SetOutputType", r)
}

func (m *imfTransform) getOutputCurrentType() (*imfMediaType, error) {
	var mt *imfMediaType
	r, _, _ := syscall.SyscallN(m.vtbl.GetOutputCurrentType, uintptr(unsafe.Pointer(m)), 0, uintptr(unsafe.Pointer(&mt)))
	return mt, mfCheck("IMFTransform::GetOutputCurrentType", r)
}

func (m *imfTransform) getOutputStreamInfo() (mftOutputStreamInfo, error) {
	var info mftOutputStreamInfo
	r, _, _ := syscall.SyscallN(m.vtbl.GetOutputStreamInfo, uintptr(unsafe.Pointer(m)), 0, uintptr(unsafe.Pointer(&info)))
	return info, mfCheck("IMFTransform::GetOutputStreamInfo", r)
}

func (m *imfTransform) processMessage(msg uint32, param uintptr) error {
	r, _, _ := syscall.SyscallN(m.vtbl.ProcessMessage, uintptr(unsafe.Pointer(m)), uintptr(msg), param)
	return mfCheck("IMFTransform::ProcessMessage", r)
}

func (m *imfTransform) processInput(s *imfSample) uintptr {
	r, _, _ := syscall.SyscallN(m.vtbl.ProcessInput, uintptr(unsafe.Pointer(m)), 0, uintptr(unsafe.Pointer(s)), 0)
	return r
}

func (m *imfTransform) processOutput(buf *mftOutputDataBuffer, status *uint32) uintptr {
	r, _, _ := syscall.SyscallN(m.vtbl.ProcessOutput, uintptr(unsafe.Pointer(m)), 0, 1, uintptr(unsafe.Pointer(buf)), uintptr(unsafe.Pointer(status)))
	return r
}

func (b *imfMediaBuffer) lock() ([]byte, error) {
	var ptr *byte
	var maxLen, curLen uint32
	r, _, _ := syscall.SyscallN(b.vtbl.Lock, uintptr(unsafe.Pointer(b)),
		uintptr(unsafe.Pointer(&ptr)), uintptr(unsafe.Pointer(&maxLen)), uintptr(unsafe.Pointer(&curLen)))
	if err := mfCheck("IMFMediaBuffer::Lock", r); err != nil {
		return nil, err
	}
	if ptr == nil || maxLen == 0 {
		return nil, nil
	}
	return unsafe.Slice(ptr, maxLen), nil
}

func (b *imfMediaBuffer) unlock() {
	syscall.SyscallN(b.vtbl.Unlock, uintptr(unsafe.Pointer(b)))
}

func (b *imfMediaBuffer) currentLength() (uint32, error) {
	var n uint32
	r, _, _ := syscall.SyscallN(b.vtbl.GetCurrentLength, uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(&n)))
	return n, mfCheck("IMFMediaBuffer::GetCurrentLength", r)
}

func (b *imfMediaBuffer) setCurrentLength(n uint32) error {
	r, _, _ := syscall.SyscallN(b.vtbl.SetCurrentLength, uintptr(unsafe.Pointer(b)), uintptr(n))
	return mfCheck("IMFMediaBuffer::SetCurrentLength", r)
}

func (s *imfSample) setTime(hns int64) error {
	var r uintptr
	if unsafe.Sizeof(uintptr(0)) == 4 {
		r, _, _ = syscall.SyscallN(s.vtbl.SetSampleTime, uintptr(unsafe.Pointer(s)), uintptr(uint32(hns)), uintptr(uint32(hns>>32)))
	} else {
		r, _, _ = syscall.SyscallN(s.vtbl.SetSampleTime, uintptr(unsafe.Pointer(s)), uintptr(hns))
	}
	return mfCheck("IMFSample::SetSampleTime", r)
}

func (s *imfSample) setDuration(hns int64) error {
	var r uintptr
	if unsafe.Sizeof(uintptr(0)) == 4 {
		r, _, _ = syscall.SyscallN(s.vtbl.SetSampleDuration, uintptr(unsafe.Pointer(s)), uintptr(uint32(hns)), uintptr(uint32(hns>>32)))
	} else {
		r, _, _ = syscall.SyscallN(s.vtbl.SetSampleDuration, uintptr(unsafe.Pointer(s)), uintptr(hns))
	}
	return mfCheck("IMFSample::SetSampleDuration", r)
}

func (s *imfSample) addBuffer(b *imfMediaBuffer) error {
	r, _, _ := syscall.SyscallN(s.vtbl.AddBuffer, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(b)))
	return mfCheck("IMFSample::AddBuffer", r)
}

func (s *imfSample) contiguousBuffer() (*imfMediaBuffer, error) {
	var b *imfMediaBuffer
	r, _, _ := syscall.SyscallN(s.vtbl.ConvertToContiguousBuffer, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(&b)))
	return b, mfCheck("IMFSample::ConvertToContiguousBuffer", r)
}

func mfCreateMediaType() (*imfMediaType, error) {
	var mt *imfMediaType
	r, _, _ := procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&mt)))
	return mt, mfCheck("MFCreateMediaType", r)
}

func mfCreateSample() (*imfSample, error) {
	var s *imfSample
	r, _, _ := procMFCreateSample.Call(uintptr(unsafe.Pointer(&s)))
	return s, mfCheck("MFCreateSample", r)
}

func mfCreateMemoryBuffer(size uint32) (*imfMediaBuffer, error) {
	var b *imfMediaBuffer
	r, _, _ := procMFCreateMemoryBuffer.Call(uintptr(size), uintptr(unsafe.Pointer(&b)))
	return b, mfCheck("MFCreateMemoryBuffer", r)
}

// mfBitrate snaps want to one of the bitrates supported by Microsoft's AAC MFT.
func mfBitrate(want int) int {
	supported := [4]int{96000, 128000, 160000, 192000}
	best := supported[0]
	bestDist := want - best
	if bestDist < 0 {
		bestDist = -bestDist
	}
	for _, bps := range supported[1:] {
		d := want - bps
		if d < 0 {
			d = -d
		}
		if d < bestDist {
			best, bestDist = bps, d
		}
	}
	return best
}

type mfCmd struct {
	fn   func() error
	done chan error
}

// mfEncoder wraps Microsoft's Media Foundation AAC-LC Encoder MFT on a
// dedicated COM-initialized OS thread.
type mfEncoder struct {
	rate         int
	ch           int
	bps          int
	asc          []byte
	mft          *imfTransform
	provides     bool
	outSize      uint32
	fedFrames    int64
	sampleFrames int64
	pcm16        []byte
	outCopy      []byte

	cmds   chan mfCmd
	done   chan struct{}
	closed bool
}

func openPlatformEncoder(f ggau.Format, bitrate int) (packetEncoder, error) {
	if f.SampleRate != 44100 && f.SampleRate != 48000 {
		return nil, unsupported("Windows Media Foundation AAC encoder supports 44100 or 48000 Hz, not %d Hz", f.SampleRate)
	}
	if err := mfplatDLL.Load(); err != nil {
		return nil, unsupported("Windows Media Foundation is unavailable: %v", err)
	}
	if err := ole32DLL.Load(); err != nil {
		return nil, unsupported("Windows COM is unavailable: %v", err)
	}

	e := &mfEncoder{
		rate: f.SampleRate,
		ch:   f.Channels,
		bps:  mfBitrate(bitrate),
		cmds: make(chan mfCmd),
		done: make(chan struct{}),
	}
	ready := make(chan error, 1)
	go e.runThread(f, ready)
	if err := <-ready; err != nil {
		<-e.done
		return nil, err
	}
	return e, nil
}

func (e *mfEncoder) runThread(f ggau.Format, ready chan<- error) {
	defer close(e.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	comErr := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	uninitCOM := false
	switch {
	case comErr == nil, errors.Is(comErr, syscall.Errno(windows.S_FALSE)):
		uninitCOM = true
	case errors.Is(comErr, syscall.Errno(windows.RPC_E_CHANGED_MODE)):
	default:
		ready <- fmt.Errorf("aac: CoInitializeEx: %w", comErr)
		return
	}
	if uninitCOM {
		defer windows.CoUninitialize()
	}

	r, _, _ := procMFStartup.Call(mfVersion, mfStartupLite)
	if err := mfCheck("MFStartup", r); err != nil {
		ready <- err
		return
	}
	defer procMFShutdown.Call()

	if err := e.initMFT(f); err != nil {
		mfRelease(&e.mft)
		ready <- err
		return
	}
	defer mfRelease(&e.mft)

	ready <- nil
	for cmd := range e.cmds {
		cmd.done <- cmd.fn()
	}
}

func (e *mfEncoder) initMFT(f ggau.Format) error {
	r, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidAACMFTEncoder)), 0, clsctxInproc,
		uintptr(unsafe.Pointer(&iidIMFTransform)), uintptr(unsafe.Pointer(&e.mft)),
	)
	if uint32(r) == regdbClassNone {
		return unsupported("Windows Media Foundation AAC encoder is not installed")
	}
	if err := mfCheck("CoCreateInstance(CLSID_AACMFTEncoder)", r); err != nil {
		return err
	}

	outType, err := mfCreateMediaType()
	if err != nil {
		return err
	}
	defer mfRelease(&outType)
	if err := errors.Join(
		outType.setGUID(&mfMTMajorType, &mfMediaTypeAudio),
		outType.setGUID(&mfMTSubtype, &mfAudioFormatAAC),
		outType.setUINT32(&mfMTAudioBitsPerSample, 16),
		outType.setUINT32(&mfMTAudioSamplesPerSec, uint32(f.SampleRate)),
		outType.setUINT32(&mfMTAudioNumChannels, uint32(f.Channels)),
		outType.setUINT32(&mfMTAudioAvgBytesPerSec, uint32(e.bps/8)),
		outType.setUINT32(&mfMTAACPayloadType, 0),
	); err != nil {
		return err
	}
	if err := e.mft.setOutputType(outType); err != nil {
		return err
	}

	inType, err := mfCreateMediaType()
	if err != nil {
		return err
	}
	defer mfRelease(&inType)
	blockAlign := uint32(f.Channels * 2)
	if err := errors.Join(
		inType.setGUID(&mfMTMajorType, &mfMediaTypeAudio),
		inType.setGUID(&mfMTSubtype, &mfAudioFormatPCM),
		inType.setUINT32(&mfMTAudioBitsPerSample, 16),
		inType.setUINT32(&mfMTAudioSamplesPerSec, uint32(f.SampleRate)),
		inType.setUINT32(&mfMTAudioNumChannels, uint32(f.Channels)),
		inType.setUINT32(&mfMTAudioBlockAlignment, blockAlign),
		inType.setUINT32(&mfMTAudioAvgBytesPerSec, uint32(f.SampleRate)*blockAlign),
	); err != nil {
		return err
	}
	if err := e.mft.setInputType(inType); err != nil {
		return err
	}

	// Read AudioSpecificConfig from MF_MT_USER_DATA (follows the 12-byte HEAACWAVEINFO tail).
	if cur, err := e.mft.getOutputCurrentType(); err == nil && cur != nil {
		defer mfRelease(&cur)
		if ud, err := cur.getBlob(&mfMTUserData); err == nil && len(ud) > 12 {
			e.asc = append([]byte(nil), ud[12:]...)
		}
	}
	if len(e.asc) == 0 {
		e.asc = makeAudioSpecificConfig(f.SampleRate, f.Channels)
	}

	info, err := e.mft.getOutputStreamInfo()
	if err != nil {
		return err
	}
	e.provides = info.flags&mftOutputProvidesSamples != 0
	e.outSize = max(info.size, 4096)

	if err := e.mft.processMessage(mftMsgNotifyBeginStreaming, 0); err != nil {
		return err
	}
	_ = e.mft.processMessage(mftMsgNotifyStartOfStream, 0)
	return nil
}

func (e *mfEncoder) do(fn func() error) error {
	if e.closed {
		return ggau.ErrClosed
	}
	done := make(chan error, 1)
	e.cmds <- mfCmd{fn: fn, done: done}
	return <-done
}

func (e *mfEncoder) config() []byte { return e.asc }
func (e *mfEncoder) bitrate() int   { return e.bps }

func (e *mfEncoder) encode(pcm []float32, emit func(unit []byte) error) error {
	if len(pcm) == 0 {
		return nil
	}
	return e.do(func() error {
		return e.feedPCM(pcm, emit)
	})
}

func (e *mfEncoder) feedPCM(pcm []float32, emit func(unit []byte) error) error {
	const maxChunkFrames = 4096
	chunkSamples := maxChunkFrames * e.ch
	chunkBytes := chunkSamples * 2
	if len(e.pcm16) < chunkBytes {
		e.pcm16 = make([]byte, chunkBytes)
	}
	for len(pcm) > 0 {
		n := min(len(pcm), chunkSamples)
		raw := e.pcm16[:n*2]
		mix.Float32ToPCM16(raw, pcm[:n])
		e.fedFrames += int64(n / e.ch)
		if err := e.feedPCMBytes(raw, emit); err != nil {
			return err
		}
		pcm = pcm[n:]
	}
	return nil
}

func (e *mfEncoder) feedPCMBytes(raw []byte, emit func(unit []byte) error) error {
	// Feed in chunks so the MFT never sees oversized single input samples.
	const maxChunkFrames = 4096
	maxBytes := maxChunkFrames * e.ch * 2
	for len(raw) > 0 {
		n := min(len(raw), maxBytes)
		chunk := raw[:n]
		raw = raw[n:]

		sample, err := e.makeInputSample(chunk)
		if err != nil {
			return err
		}
		for {
			hr := e.mft.processInput(sample)
			if int32(hr) >= 0 {
				mfRelease(&sample)
				break
			}
			if uint32(hr) == mfErrNotAccepting {
				emitted, err := e.drainOutputs(emit)
				if err != nil {
					mfRelease(&sample)
					return err
				}
				if emitted == 0 {
					mfRelease(&sample)
					return mfCheck("IMFTransform::ProcessInput", hr)
				}
				continue
			}
			mfRelease(&sample)
			return mfCheck("IMFTransform::ProcessInput", hr)
		}
		if _, err := e.drainOutputs(emit); err != nil {
			return err
		}
	}
	return nil
}

func (e *mfEncoder) makeInputSample(raw []byte) (*imfSample, error) {
	buf, err := mfCreateMemoryBuffer(uint32(len(raw)))
	if err != nil {
		return nil, err
	}
	dst, err := buf.lock()
	if err != nil {
		mfRelease(&buf)
		return nil, err
	}
	copy(dst, raw)
	buf.unlock()
	if err := buf.setCurrentLength(uint32(len(raw))); err != nil {
		mfRelease(&buf)
		return nil, err
	}
	sample, err := mfCreateSample()
	if err != nil {
		mfRelease(&buf)
		return nil, err
	}
	if err := sample.addBuffer(buf); err != nil {
		mfRelease(&buf)
		mfRelease(&sample)
		return nil, err
	}
	mfRelease(&buf)
	frames := int64(len(raw) / (e.ch * 2))
	pts := e.sampleFrames * 10_000_000 / int64(e.rate)
	dur := frames * 10_000_000 / int64(e.rate)
	if err := errors.Join(sample.setTime(pts), sample.setDuration(dur)); err != nil {
		mfRelease(&sample)
		return nil, err
	}
	e.sampleFrames += frames
	return sample, nil
}

func (e *mfEncoder) drainOutputs(emit func(unit []byte) error) (int, error) {
	emitted := 0
	for {
		var out mftOutputDataBuffer
		if !e.provides {
			sample, err := mfCreateSample()
			if err != nil {
				return emitted, err
			}
			buf, err := mfCreateMemoryBuffer(e.outSize)
			if err != nil {
				mfRelease(&sample)
				return emitted, err
			}
			if err := sample.addBuffer(buf); err != nil {
				mfRelease(&buf)
				mfRelease(&sample)
				return emitted, err
			}
			mfRelease(&buf)
			out.sample = sample
		}

		var status uint32
		hr := e.mft.processOutput(&out, &status)
		mfRelease(&out.events)
		if uint32(hr) == mfErrNeedMoreInput {
			mfRelease(&out.sample)
			return emitted, nil
		}
		if int32(hr) < 0 {
			mfRelease(&out.sample)
			return emitted, mfCheck("IMFTransform::ProcessOutput", hr)
		}
		if out.sample == nil {
			continue
		}
		err := e.emitSample(out.sample, emit)
		mfRelease(&out.sample)
		if err != nil {
			return emitted, err
		}
		emitted++
	}
}

func (e *mfEncoder) emitSample(sample *imfSample, emit func(unit []byte) error) error {
	buf, err := sample.contiguousBuffer()
	if err != nil {
		return err
	}
	defer mfRelease(&buf)
	curLen, err := buf.currentLength()
	if err != nil {
		return err
	}
	if curLen == 0 {
		return nil
	}
	raw, err := buf.lock()
	if err != nil {
		return err
	}
	n := min(int(curLen), len(raw))
	if cap(e.outCopy) < n {
		e.outCopy = make([]byte, n)
	} else {
		e.outCopy = e.outCopy[:n]
	}
	copy(e.outCopy, raw[:n])
	buf.unlock()

	return emit(e.outCopy)
}

func (e *mfEncoder) flush(emit func(unit []byte) error) (leading, trailing int64, err error) {
	err = e.do(func() error {
		if e.fedFrames < mfMinFrames {
			pad := make([]byte, int(mfMinFrames-e.fedFrames)*e.ch*2)
			if err := e.feedPCMBytes(pad, emit); err != nil {
				return err
			}
		}
		_ = e.mft.processMessage(mftMsgNotifyEndOfStream, 0)
		if err := e.mft.processMessage(mftMsgCommandDrain, 0); err != nil {
			return err
		}
		_, err := e.drainOutputs(emit)
		return err
	})
	if err != nil {
		return 0, -1, err
	}
	// Microsoft's AAC MFT aligns output sample 0 with input sample 0 (0 leading
	// priming frames), so all extra frames at the end are trailing padding.
	return 0, -1, nil
}

func (e *mfEncoder) close() {
	if e.closed {
		return
	}
	e.closed = true
	close(e.cmds)
	<-e.done
}
