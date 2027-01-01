# ggau 설계

상태: 5차 (2026-12-28). macOS, Windows, Linux의 1차 구현이 있다. 실제 장치에서 확인한 범위는 [13절](#13-단계와-검증-상태)에 적는다.

ggau는 Go용 크로스 플랫폼 오디오 라이브러리다. 첫 사용자는 [ggui](https://github.com/ironpark/ggui)이며 재생, 녹음, 음성 통화, 파형 표시를 다룬다.

표기:

- **확인**: 소스를 읽거나 실행해서 직접 본 것
- **미확인**: 아직 검증하지 못한 것
- **P**: Go가 고루틴을 동시에 실행하는 슬롯. 개수는 `GOMAXPROCS`다.

측정값은 [부록 A](#부록-a-측정)에 모았다.

## 1. 범위

1차 범위:

- 효과음과 미디어 재생, 스트리밍
- 마이크 녹음, 장치 목록과 선택
- 에코 제거(AEC)를 쓰는 양방향 음성 통화
- 파일 파형과 실시간 레벨 표시에 필요한 데이터
- macOS, Windows, Linux. 사용자는 cgo 없이 빌드한다.
- 브라우저(`js/wasm`)는 기본 장치의 재생과 녹음만
- 장치 없이 결정적으로 도는 테스트

범위 밖:

- 네트워크 전송과 시그널링. 앱이 `pion/webrtc` 등으로 처리한다.
- 브라우저 안의 음성 통화. 브라우저의 WebRTC를 쓰는 편이 낫다.
- DAW나 악기 수준의 10ms 안팎 지연
- 3채널 이상 출력(Opus와 AAC의 3~8채널 파일은 스테레오로 섞어 읽는다), 3D 음향, 임의 노드 그래프
- 모바일
- BSD 장치 지원. ggui가 BSD를 지원하므로 null 드라이버로 빌드만 되게 한다.

## 2. 결정

| # | 결정 | 이유 |
|---|---|---|
| D1 | ggau는 ggui를 모르는 독립 모듈이다. 연동은 ggui 저장소의 선택 패키지 `ggui/audio`가 맡는다. | ggfx, ggwd, keychain과 같은 구성. 오디오를 쓰지 않는 앱은 링크하지 않는다. |
| D2 | Go와 purego로만 만든다. 네이티브 라이브러리는 넣지 않는다. | A.2에서 Go 콜백으로 통화 입출력이 유지됐다. 부족한 사례가 나오면 다시 검토한다. |
| D3 | 통화 중에는 P를 2개 늘린다. | P가 모두 바쁘면 오디오 콜백이 Go에 들어오지 못한다(A.1). |
| D4 | 출력 드라이버는 oto에서 포팅하고 `FORK.md`와 `NOTICE.md`에 출처를 남긴다. | oto의 제약이 공개 API에 있어 감싸서 풀 수 없다. 둘 다 Apache-2.0이다. |
| D5 | miniaudio는 구조만 참고하고 바인딩하지 않는다. | 3.2 |
| D6 | 통화는 입출력을 묶은 `Session`으로 연다. | macOS의 음성 처리 유닛이 마이크와 스피커를 함께 다룬다. |
| D7 | AEC는 OS 기능만 쓰고 상태를 그대로 알린다. | 순수 Go AEC를 찾지 못했다. AEC가 없을 때 헤드셋을 권하는 것은 앱의 몫이다. |
| D8 | Opus는 `pion/opus`를 쓰고 통화 기본값은 모노 32kbps로 한다. | 할당이 없고 libopus와 호환되며, 이 비트레이트부터 libopus voip 모드와 비슷했다(A.4). |
| D9 | 엔진의 샘플레이트는 48kHz로 고정하고 장치 경계에서만 변환한다. | 장치나 세션이 바뀌어도 플레이어와 Clip이 영향을 받지 않는다. |
| D10 | 엔진은 여러 개 만들 수 있다. 동시에 하나만 되는 자원은 드라이버가 오류로 알린다. | 병렬 테스트와 명확한 `Close`. |

## 3. 참고 프로젝트

### 3.1 oto

no-cgo 출력 드라이버를 가져온다. 기능은 플랫폼마다 다르다(**확인**).

| | macOS | Windows | PulseAudio / ALSA | 브라우저 |
|---|---|---|---|---|
| 출력 | AudioQueue | WASAPI, WinMM | 있음 | AudioWorklet |
| 재생 위치 보고 | 있음 | 없음 (TODO) | 있음 | 있음 |
| 장치·서비스 복구 | 큐가 무효화되면 재생성 | 500ms 폴링과 재시도 | 스트림 재연결 없음 | 해당 없음 |
| 기본 버퍼 | 128ms (48kHz 스테레오) | 50ms | 100ms / 확인 안 함 | 채널당 2048프레임 |

포팅할 때 바꿀 것:

- 프로세스당 Context 하나, 닫을 수 없음, 고정 샘플레이트, `io.Reader` 바이트 API
- macOS 콜백이 의존하는 전역 `theContext`
- Windows 복구 중에도 믹서를 계속 소비하는 동작. 파일 재생이 건너뛴다.
- 큐를 다시 만들 때마다 `NewCallback`을 부르는 구조. purego 콜백은 프로세스당 2,000개이고 해제되지 않으므로 콜백 하나를 공유하고 인스턴스는 사용자 데이터로 구분한다.

새로 만든 것: 녹음, 통화, 장치 목록과 선택, 변경 알림, Windows 재생 위치(`IAudioClock`), 장치 손실 보고. PulseAudio는 `jfreymuth/pulse`의 상위 클라이언트가 끊긴 연결을 다 알리지 못해 `proto` 패키지로 직접 구현했다. 파일별 출처는 `FORK.md`에 있다.

### 3.2 miniaudio

참고할 것: data source, sound, group 계층. 메모리 디코드와 스트리밍 구분, 페이드와 예약 재생, null 백엔드, 장치 알림.

바인딩하지 않는 이유:

- 플랫폼별 공유 라이브러리를 배포해야 하고, 버전 간 ABI를 보장하지 않는다.
- purego로 부르는 방식은 `js/wasm`에서 쓸 수 없다.
- 녹음, 양방향, 루프백(WASAPI)은 있지만 AEC는 없다. 양방향 링 버퍼는 입출력 클럭 차이를 보정하지 않는다.

## 4. 실시간성

### 4.1 알게 된 것

- 측정한 부하에서 끊김은 GC가 아니라 **P가 모두 바쁠 때** 생겼다. 코어 26개가 비어 있어도 P 4개가 모두 바쁘면 끊겼고, GC가 초당 1,200회 돌아도 P에 여유가 있으면 끊기지 않았다.
- 코어가 모두 바빠도 빈 P가 있으면 콜백은 제때 돌았다. OS가 오디오 스레드를 먼저 실행하기 때문으로 보인다.
- 일반 고루틴은 빈 P가 있어도 늦을 수 있다. 전 코어 포화에서 45초 동안 최대 81ms까지 늦었다.
- purego 콜백은 진입할 때마다 전역 락을 잡고 `reflect`로 호출한다(**확인**). 엄밀한 실시간 규칙은 지킬 수 없으며, 측정한 조건에서 충분했을 뿐이다.

### 4.2 버퍼

실제 통화로 조정하기 전의 초기값이다. 역할이 다른 버퍼를 하나의 값으로 묶지 않는다.

| 버퍼 | 초기값 | 역할 |
|---|---|---|
| 재생 출력 큐 | 100ms. 효과음 위주면 50ms를 고를 수 있다. | 믹서 고루틴의 지연을 견딘다. |
| 녹음 링 버퍼 | 1초 | 디스크와 고루틴의 지연을 흡수한다. |
| 통화 출력 링 버퍼 | 20ms에서 시작해 최대 100ms | 비면 늘리고, 안정되면 천천히 줄인다. |
| 네트워크 지터 버퍼 | 도착 분포로 추정 | 7.3 |

통화의 편도 지연은 Opus 프레임 20ms, 지터 버퍼, 출력 링 버퍼, 양쪽 장치 지연, 네트워크 지연의 합이다. 잡음 제거를 거치면 20~30ms가 더해진다. 출력 링 버퍼가 100ms까지 늘면 대화가 불편해진다.

### 4.3 스레드 규칙

- **재생:** OS가 미리 채운 버퍼를 소비한다. AudioQueue도 버퍼를 돌려줄 때 Go로 들어오지만, 큐에 남은 버퍼가 그 지연을 가린다.
- **통화(macOS):** VPIO 콜백을 Go로 둔다. 콜백 본문은 링 버퍼 복사와 타임스탬프 기록만 하고 할당, 락, 채널을 쓰지 않는다. 입력은 `AudioUnitRender`로 받는다. 출력 링 버퍼가 비면 무음을 내고 횟수를 센다. 콜백의 프레임 수는 매번 다를 수 있다.
- **믹서:** 파일 재생은 드라이버의 버퍼 채우기에서, 통화는 전용 고루틴에서 섞는다. OS 스레드에 고정하거나 우선순위(QoS)를 올리면 오히려 더 늦어져 일반 고루틴으로 둔다(A.5).
- **사용자 코드:** `Source`와 `Sink`는 믹서나 콜백에서 부르지 않는다. 전용 고루틴이 버퍼를 채우고 비운다.
- **제어:** 명령으로 믹서에 보낸다. 위치와 레벨은 원자적 스냅샷으로 읽는다. 연속된 탐색은 마지막 것만 남긴다.

### 4.4 P 늘리기

`GOMAXPROCS`는 프로세스 전체의 설정이므로 규칙을 정해 둔다.

- 첫 세션을 열 때 2개 늘리고 마지막 세션을 닫을 때 되돌린다.
- 되돌리기 전에 현재 값이 ggau가 정한 값인지 확인한다. 앱이 그 사이에 바꿨으면 건드리지 않는다.
- 값을 직접 정하면 Go의 자동 조정이 꺼진다. 올리기 전에 기본값으로 한 번 바꿔 비교해 앱이 기본값을 쓰고 있었는지 알아내고, 그랬으면 `runtime.SetDefaultGOMAXPROCS`로 되돌린다.
- `SessionConfig.KeepProcs`로 끌 수 있다.
- 앱의 계산 고루틴이 늘린 P까지 채우면 다시 끊긴다. 작업 수를 `GOMAXPROCS`에 맞추는 코드가 그렇다. 세션은 끊긴 횟수를 통계로 알린다.

## 5. 구조

```
ggau/                  Format, Source, Sink, Clip, Engine, Player, Bus, Recorder, Session, Device
ggau/codec/wav         WAV 읽기와 쓰기
ggau/codec/flac        FLAC 읽기 (mewkiz/flac)
ggau/codec/mp3         MP3 읽기 (hajimehoshi/go-mp3)
ggau/codec/vorbis      Ogg Vorbis 읽기 (jfreymuth/oggvorbis)
ggau/codec/opus        Ogg Opus 읽기와 쓰기 (pion/opus)
ggau/codec/aac         MP4와 ADTS의 AAC 읽기(gen2brain/aac)와 OS 인코더 쓰기(AudioToolbox, Media Foundation)
ggau/codec/native      OS 네이티브 디코더 (macOS AudioToolbox, Windows Media Foundation)
ggau/voice             Opus 송수신, 지터 버퍼, 손실 은닉, 클럭 보정
ggau/voice/denoise     녹음한 말소리의 잡음 제거 (VoiceBlender/rnnoise-go)
ggau/peaks             파형용 다단계 min/max/RMS
ggau/ggautest          가상 마이크와 스피커, 수동 시계
ggau/internal/driver   엔진과 드라이버 사이의 계약
ggau/internal/...      coreaudio, wasapi, linuxaudio(PulseAudio, ALSA), webaudio(js/wasm), null
ggau/internal/mix      리샘플러, 링 버퍼

ggui/audio             컨트롤러, Waveform, LevelMeter, audiotest (ggui 저장소에 구현됨)
```

```
재생:  Source → 디코드 고루틴 → 리샘플 → 플레이어 버퍼 → 믹서(Bus) → 출력
녹음:  입력 → 링 버퍼 → 기록 고루틴 → Sink
                     └→ 레벨, peaks
통화:  마이크 → AEC(OS) → 링 버퍼 → Opus 인코드 → 앱(네트워크)
       앱(네트워크) → 지터 버퍼 → Opus 디코드 → 믹서 → 링 버퍼 → 스피커
```

내부 형식은 float32 인터리브, 48kHz다. 볼륨 변경, 정지, 탐색에는 짧은 램프를 넣는다.

코덱은 모두 순수 Go 구현을 감싸며(`mewkiz/flac` Unlicense, `hajimehoshi/go-mp3` Apache-2.0, `jfreymuth/oggvorbis` MIT, `pion/opus` MIT, `gen2brain/aac` MIT), 각 패키지가 `ggau.Source`·`Seeker`·`Sized`를 구현한다.

## 6. API

### 6.1 데이터

```go
type Format struct {
	SampleRate int
	Channels   int // 1 또는 2
}

type Source interface {
	Format() Format
	// len(dst)는 채널 수의 배수다. n은 프레임 수이며,
	// io.Reader처럼 n > 0과 err를 함께 돌려줄 수 있다.
	ReadFrames(ctx context.Context, dst []float32) (n int, err error)
}

// 선택 인터페이스
type Seeker interface {
	CanSeek() bool // 파이프처럼 실제로는 탐색할 수 없는 소스를 가려낸다
	SeekFrame(ctx context.Context, frame int64) error
}
type Sized interface {
	Frames() (n int64, known bool)
}
type Live interface {
	// MaxReadAhead가 있는 소스는 이 시간보다 앞서 읽지 않는다.
	MaxReadAhead() time.Duration
}

type Sink interface {
	Start(Format) error // 장치를 연 뒤 한 번
	WriteBlock(Block) error
	Close() error
}

type Block struct {
	Samples []float32 // WriteBlock이 끝날 때까지만 유효
	Frame   int64     // 스트림 기준 첫 프레임. 누락된 프레임도 세며, 장치를 다시 열어도 이어진다
	Gap     int64     // 바로 앞에서 누락된 프레임 수. 장치를 다시 여는 동안도 포함한다
	Time    time.Time // 취득 시각. 모르면 zero
	Epoch   int       // 장치를 다시 열 때마다 증가
}
```

`Live`가 없으면 플레이어가 통화 음성을 미리 읽어 지터 버퍼를 비우고 지연을 늘린다. 음성 수신기는 20ms를 돌려준다.

### 6.2 재생

```go
eng := ggau.New(ggau.Config{}) // 장치는 처음 쓸 때 연다
defer eng.Close()
cancel := eng.Subscribe(handle) // 여러 곳에서 따로 구독할 수 있다
cancelDev := ggau.On(eng, func(ggau.DevicesChanged) { /* 장치 목록 갱신 */ })

music := ggau.NewBus("music")
eng.Play(click) // 메모리에 디코드한 Clip

p := eng.NewPlayer(src, ggau.OnBus(music), ggau.WithLoop(false), ggau.OnState(onState))
defer p.Close()
p.Play()
err := p.Seek(30 * time.Second) // CanSeek가 false면 바로 오류를 내고 재생은 계속한다
p.FadeTo(0, 300*time.Millisecond)
p.SetMuted(true)        // 볼륨을 유지한 채 짧은 램프로 음소거
pos := p.Position()     // 추정 청취 위치
<-p.Done()
err = p.Err()
```

`Engine`, `Bus`, `Player` 모두 `Volume`/`SetVolume`/`FadeTo`/`Muted`/`SetMuted`를 갖는다. `Format.Frames`와 `Format.Duration`으로 시간과 프레임을 변환한다.

### 6.3 녹음

```go
rec, err := eng.Record(ctx, wav.NewWriter(f), ggau.RecordConfig{Device: mic})
stats, err := rec.Stop() // 남은 버퍼를 쓰고 Sink를 닫는다. 길이와 누락 구간 목록
<-rec.Done()             // 장치가 사라져 저절로 끝나도 닫힌다. 이유는 rec.Err()
```

형식의 기본값은 48kHz 모노이며 `RecordConfig`로 바꿀 수 있다. 정해진 형식은 `Sink.Start`로 전달한다. WAV는 누락 구간을 무음으로 채워 시간축을 지킨다. 음성 처리를 거치지 않은 원음을 기록한다. 파일로 남기면서 파형도 그리려면 `ggau.Tee(file, peaks)`로 묶는다. 하나가 실패하면 녹음 전체가 끝난다.

`RecordConfig{Source: ggau.Playback}`는 마이크 대신 출력 장치가 내는 소리를 녹음한다. 화면 공유에 소리를 함께 보낼 때 쓴다. 이 앱이 낸 소리도 들어간다. `Device`는 출력 장치의 ID이고, 비워 두면 기본 출력을 따라간다. 장치의 볼륨과 음소거가 녹음에도 적용될 수 있다. 가상 sink에서는 PulseAudio와 PipeWire 모두 그랬다.

| 플랫폼 | 방법 |
|---|---|
| Windows | WASAPI 루프백. 아무것도 재생하지 않는 동안에는 데이터가 오지 않는다. 그 시간이 누락 구간으로 잡히는지는 **미확인**이다. 실제 장치에서 시험하지 않았다. |
| Linux | PulseAudio와 PipeWire에서 sink의 monitor. sink가 사라졌을 때 서버가 스트림을 마이크로 옮기지 못하게 `NoMove`로 연다. ALSA만 있으면 `ErrUnsupported`다. |
| macOS, 웹 | 아직 없다. `ErrUnsupported`를 돌려준다. |

### 6.4 통화

```go
call, err := eng.OpenSession(ctx, ggau.SessionConfig{
	Echo: ggau.EchoPreferred, Input: mic, Output: spk,
})
defer call.Close()

send := voice.NewSender(voice.SenderConfig{}, func(p voice.Packet) { /* 네트워크로 */ })
rec, err := call.Record(ctx, send) // Sender는 Sink다. rec.Stop()으로 따로 멈출 수 있다

peer := voice.NewReceiver(voice.ReceiverConfig{}) // Receiver는 Source이고 Live다
call.NewPlayer(peer).Play()                       // 상대방마다 하나씩
peer.Push(packet, arrived)

call.SetMuted(true)             // 송신만 무음으로 바꾼다. 장치와 AEC는 계속 돈다
call.SetDevices(newMic, newSpk) // 통화 중 입출력 장치를 한 번에 바꾼다
call.Echo()                     // Unknown, Unavailable, Inactive, Active
call.Stats()                    // 끊긴 횟수, 버퍼 길이, 손실
<-call.Done()                   // Close를 불렀거나 장치가 사라졌다. 이유는 call.Err()
```

`Record`는 여러 번 부를 수 있어, 통화하면서 내 음성을 파일로도 남기고 따로 멈출 수 있다. 세션이 죽으면 그 플레이어와 녹음도 같은 이유로 끝난다. 상대방까지 섞은 녹음은 12절의 질문으로 남긴다.

### 6.5 공통 계약

- 여는 함수의 `ctx`는 여는 동안만 유효하다. 이후 수명은 `Stop`과 `Close`가 정한다.
- `Stop`은 남은 데이터를 처리하고 `Close`는 버린다. `Close`는 여러 번 불러도 된다.
- `ReadFrames`와 `SeekFrame`은 `ctx`가 취소되면 돌아와야 한다. 돌아오지 않는 소스는 기다리지 않고 떼어 낸다.
- 메서드는 여러 고루틴에서 동시에 부를 수 있다. 탐색 전에 읽던 데이터는 버린다.
- `Done`은 마지막 소리가 들린 뒤 닫힌다. 끝난 뒤 `Seek`나 `Play`를 부르면 새 채널을 준다.
- 소스가 준 NaN과 무한대는 0으로 바꾼다. 손상된 음성 패킷도 ±1을 넘지 못한다.
- `Sink`는 `Record`가 실패해도 정확히 한 번 닫는다.
- 오프라인 변환에는 `Copy(ctx, dst, src)`와 형식 어댑터 `Convert(src, to)`, `ConvertSink(dst, to)`를 쓴다. `Copy`도 어떤 경로로 끝나든 `dst`를 정확히 한 번 닫고, `ConvertSink`는 `Tee`나 `voice/denoise` 같은 `Sink` 체인에 끼워 샘플레이트와 채널 수를 맞춘다.
- 끝난 플레이어는 `Close`하지 않아도 고루틴을 붙잡지 않는다. 다시 재생하면 새로 시작한다.
- 플레이어, 녹음, 세션이 끝난 것과 그 이유는 각자의 `Done`과 `Err`로 알린다. 엔진과 장치의 오류는 `Subscribe`로 전달한다. `Play(clip)`의 장치 열기 실패도 여기로 온다.
- 구독자마다 전용 고루틴에서 순서대로 부른다. 늦게 돌아와도 오디오와 다른 구독자를 막지 않는다.

### 6.6 장치

- `Devices(ctx, kind)`는 `DeviceList`(`Devices`, `Incomplete`, `Default()`)를 돌려주며 변경은 `Subscribe` 또는 `ggau.On[DevicesChanged]`로 받는다. 브라우저는 권한을 받기 전에는 목록이 불완전하므로 `Incomplete`로 표시한다.
- 기본 장치를 쓰는 스트림은 기본 장치를 따라간다. OS가 옮겨 주면 그대로 두고, 아니면 드라이버가 알려 엔진이 다시 연다.
- 장치가 사라졌는지는 드라이버의 `ErrNoDevice`만으로 판단한다. 목록은 화면에 보여 주는 용도이며, 목록에 없는 장치도 ID로 열 수 있다.
- 다시 열면 될 만한 문제는 `ErrDeviceChanged`로 구분해 간격을 늘리며 재시도한다. 그동안 새로 부른 효과음은 쌓지 않고 버린다.
- 지정한 장치가 사라지면 알리고 멈춘다. `Engine.SetOutput`으로 다른 장치를 고를 수 있다.
- 다시 여는 동안 장치 큐에 남아 있던 소리(약 100ms)는 재생되지 않고 넘어간다.
- 복구하는 동안 파일 재생은 멈추고, `Live` 소스는 밀린 데이터를 버린다.
- 재생할 것이 없으면 출력 장치를 멈춘다. 세션이 열려 있는 동안은 상대방이 조용해도 멈추지 않는다.

## 7. 통화

### 7.1 AEC

| 플랫폼 | 방법 | 상태 |
|---|---|---|
| macOS | VoiceProcessingIO 오디오 유닛(VPIO) | 서로 다른 입출력 장치에서 양방향 동작과 에코 감소를 **확인**했다. 감소량은 다시 재야 한다(A.3). 블루투스, 통화 중 장치 변경, 동시 발화는 **미확인**. |
| Windows | WASAPI 통화 범주. 기준 출력은 `IAcousticEchoCancellationControl`로 지정 | 이 인터페이스는 빌드 22621부터이고([문서][win-aec]) 장치가 지원하지 않을 수 있다. 적용 여부는 [`IAudioEffectsManager`][win-fx]로 읽는다. 에코 제거가 없는 장치를 `Unavailable`로 읽는 것까지 **확인**했다. 켜고 끄기, 실제 에코 감소, Windows 10은 **미확인**이다. |
| Linux | PipeWire나 PulseAudio의 echo-cancel 가상 장치 | [모듈][pw-aec]이 있다. 마이크와 출력을 모두 가상 장치로 보내야 한다. 이미 있는 쌍을 찾아 쓰고, 사용자의 소리 설정은 바꾸지 않는다. 컨테이너에서 연결은 **확인**했고 실제 에코 감소는 **미확인**이다. |

- 상태는 `Unknown`, `Unavailable`, `Inactive`, `Active`이다. `Active`는 OS가 켰다는 뜻이며 에코가 실제로 사라졌다는 보장은 아니다.
- `EchoRequired`는 `Active`를 확인하지 못하면 실패한다. `EchoPreferred`는 AEC 없이도 연다.
- 장치가 바뀌면 다시 확인하고 `EchoChanged` 이벤트로 알린다.
- macOS에서 세션을 여는 데 2.3~4.6초가 걸렸다. 앱은 "연결 중"을 보여야 한다.

`AVAudioEngine`의 음성 처리는 끊기지 않았지만 입력이 100ms 단위로 와서 기본 경로로 쓰지 않는다(A.2). 소프트웨어 대안으로는 [Rust 이식판][sonora]과 [cgo 바인딩][apm]만 찾았다. AEC3를 Go로 옮기는 일은 별도 프로젝트 규모다.

### 7.2 Opus

`pion/opus`의 제약(**확인**):

- 일반 인코더는 48kHz, 20ms 프레임, CELT만 쓴다. CELT 패킷에는 손실 복구 정보(FEC)가 없으므로 보낸 음성의 손실은 은닉으로만 견딘다. `Sender.SetLoss`로 손실률을 알리면 손실이 덜 번지게 인코드한다.
- SILK 인코더는 별도의 모노 `int16` 함수다. 비트레이트 제어, 스테레오, 하이브리드가 없다. 24kbps 이하의 음질이 필요해지면 이 부분이 걸린다.
- 손실 은닉 함수는 `int16`만 받는다.

측정한 커밋 `c483aaee`에 고정했다. 태그 v0.2.0보다 뒤의 커밋이다.

### 7.3 지터와 클럭

둘은 따로 제어한다. 패킷이 몰릴 때 리샘플 비율을 바꾸면 음높이가 흔들린다.

- **지터:** 도착 시각 분포로 목표 지연을 정한다. 순서를 맞추고, 늦은 패킷은 버리고, 손실은 은닉한다. 지연은 무음 구간에서 조정하고 상한을 둔다.
- **손실 복구:** libopus를 쓰는 상대는 앞 패킷의 저음질 사본(FEC)을 함께 보낼 수 있다. 20ms 이하 프레임 하나짜리 패킷에서 이를 찾아, 바로 앞의 패킷이 빠졌으면 은닉 대신 쓴다. 말이 다시 시작되는 첫 패킷도 이렇게 살린다. 음악용 형식(CELT)의 패킷 바로 뒤에서는 디코더가 사본을 쓰지 못한다. 다음 패킷이 와야 쓸 수 있으므로, 최근 손실이 1%를 넘고 사본이 있을 때만 목표 지연에 패킷 하나만큼을 더한다. 손실이 0.5% 밑으로 내려가거나 패킷 500개 동안 사본이 없으면 되돌린다. 손실은 패킷 500개쯤의 평균으로 본다.
- **클럭 차이:** 수신 쪽에서만 보정한다. 장기 추세를 추정해 리샘플 비율을 좁은 범위(초기값 ±0.1%)에서 바꾼다.
- 송신은 마이크 클럭을 그대로 따른다. 마이크와 스피커의 차이는 OS AEC에 맡기고 그 안쪽을 리샘플하지 않는다.

목표 지연은 최근 패킷의 98%를 받아 낼 만큼에 5ms를 더한 값이다. 시뮬레이션 결과는 A.6에 있다.

`Sender`와 `Receiver`의 기본은 모노다. 화면공유 소리나 음악에는 `Channels: 2`를 쓴다. 수신 쪽 채널 수는 패킷과 무관하게 정할 수 있다. 비트레이트는 통화 중 `Sender.SetBitrate`로 바꾼다.

`voice.Packet`은 순번, 48kHz 기준 미디어 타임스탬프, 페이로드를 담는다. RTP 헤더는 앱이 만든다.

### 7.4 잡음 제거

에코 제거는 OS에 맡기지만 잡음 제거는 Linux에서 기대할 수 없어 `voice/denoise`가 한다. 녹음과 `Sender` 사이에 끼우는 `Sink`라서 파일 녹음에도 쓸 수 있고, 쓰지 않는 앱에는 가중치 3.5MB가 들어가지 않는다.

- 신경망은 RNNoise이고, C 원본을 순수 Go로 옮긴 [rnnoise-go][rnnoise-go]를 쓴다. 코드와 가중치는 BSD-3-Clause다.
- 소리는 최대 30ms 늦게 나오지만 프레임 번호와 시각은 원래대로다. 누락 구간에서는 안에 남은 소리를 내보내고 새로 시작한다.
- 끄면 원음을 같은 지연으로 보내므로 통화 중에 켜고 꺼도 소리가 빠지거나 겹치지 않는다.
- `Speech`는 지금 말하고 있을 확률이다. 꺼져 있어도 계산한다.
- 말소리만 남긴다. 음악이나 화면 공유의 소리에는 쓰지 않는다.

### 7.5 Opus 파일

`codec/opus`는 통화와 같은 `pion/opus`로 디코드하고, Ogg 컨테이너는 직접 읽는다. `pion/opus/pkg/oggreader`는 앞에서부터만 읽어 길이를 알거나 탐색할 수 없다.

- 출력은 항상 48kHz이며 1~2채널이다. 3~8채널 파일은 RFC 7845 5.1.1.5절의 계수로 스테레오로 섞는다. 5채널부터는 계수의 합이 2라서 큰 소리는 1을 넘을 수 있고, 믹서가 이를 자른다. 헤더의 출력 게인을 적용한다. 태그의 R128 게인은 적용하지 않는다.
- 인코더 지연(pre-skip)과 끝의 채움을 잘라 원본 길이와 같게 한다(RFC 7845).
- 탐색은 페이지의 위치 값(granule)으로 이분 탐색하고, 목표보다 400ms 앞에서부터 디코드해 버린다. RFC의 최소값은 80ms이지만 그때는 오차가 남는 음악이 있었다.
- 잃어버린 페이지 자리는 다음 페이지의 위치 값에 맞춰 무음으로 채운다. 그래서 길이와 탐색 위치가 그대로다. 10분이 넘는 틈은 잘못된 위치 값으로 보고 무시한다.
- 이어 붙인 스트림은 첫 번째만 읽는다. 일련번호가 같아도 구분하지만, 두 파일의 비트레이트가 크게 다르면 길이를 잘못 알 수 있다. 이때도 재생은 첫 번째 파일의 끝에서 멈춘다.
- 쓰기(`Writer`)는 `ggau.Sink`를 구현하며 모든 플랫폼에서 순수 Go로 동작한다. 48kHz가 아닌 입력은 `internal/mix.Resampler`로 48kHz로 변환하고 원본 샘플레이트는 `OpusHead`에 남긴다. CELT 겹침 지연(120프레임)을 `pre-skip`으로 기록하고 마지막 페이지의 granule을 정확히 맞춰 `codec/opus.Reader`가 원본 길이를 그대로 읽는다. 누락 구간은 기본으로 무음으로 채우며 `SkipGaps`로 건너뛸 수 있다.

### 7.6 AAC 파일

`codec/aac`의 읽기는 `gen2brain/aac`로 디코드한다. AAC-LC, HE-AAC, HE-AAC v2를 읽고 의존성이 없다. MP4(`.m4a`)와 ADTS(`.aac`) 컨테이너는 직접 읽고 쓴다.

- 출력은 파일의 샘플레이트이며 1~2채널이다. HE-AAC는 확장된 샘플레이트로 읽고, 모노이면 디코더가 2채널로 낸다. 3~8채널 파일은 `codec/opus`와 같은 계수로 섞는다. 채널 배치를 파일이 직접 적은 경우(PCE)에는 디코더가 그 배치를 알려 주지 않아 흔한 배치로 본다. 4채널이면 앞 둘과 뒤 둘, 7채널이면 양옆 둘과 뒤 하나가 있는 6.1이다.
- HE-AAC인지는 헤더에 없을 수 있어, 여는 동안 처음 24개 단위를 디코드해 알아낸다. 디코드에 실패한 단위가 바꾼 형식은 따르지 않는다.
- 인코더 지연과 끝의 채움은 iTunes의 `iTunSMPB` 태그나 편집 목록(`elst`)대로 잘라 원본 길이와 같게 한다. ADTS에는 이 정보가 없어 그대로 둔다.
- MP4는 표에서, ADTS는 열 때 만든 색인에서 위치를 찾는다. 목표보다 2단위 앞에서부터 디코드해 버린다. HE-AAC는 헤더가 0.5초쯤마다 오므로 32단위 앞에서부터 한다.
- 손상된 단위는 무음이 되고 길이는 그대로다. ADTS는 사라진 프레임의 길이를 알 수 없어 그만큼 짧아진다.
- 표의 숫자만으로 메모리나 재생 시간이 커지지 않게 한다. 소리를 담을 수 없을 만큼 작거나 파일 밖에 있는 단위가 1000개를 넘는 MP4는 거절하고, 여는 동안 ADTS 스트림에서 프레임이 아닌 데이터는 1MiB까지만 넘긴다. 파일에서는 프레임 없이 64MiB가 지나면 거기서 끝난 것으로 본다. 앞의 ID3 태그는 16개, 합쳐서 64MiB까지 읽는다.
- 조각난 MP4(`mvex`가 있는 파일), 암호화된 파일, 도중에 형식이 바뀌는 트랙과 ADTS, 탐색할 수 없는 MP4는 읽지 않는다. 편집이 여러 개이면 시작 위치만 따른다.
- AAC의 일부에는 나라에 따라 특허가 남아 있을 수 있다. import하지 않는 앱에는 들어가지 않는다.
- 쓰기(`Writer`)는 `ggau.Sink`를 구현하며 OS 내장 AAC-LC 인코더로 원시 패킷을 만들고 순수 Go 묵서로 MP4(`.m4a`) 또는 ADTS(`.aac`)를 쓴다. `io.WriteSeeker`에는 기본으로 `.m4a`(4GiB 초과 시 64비트 `mdat`와 `co64`로 전환, `iTunSMPB`와 `elst`로 정확한 무공백 길이 기록)를 쓰고, 탐색할 수 없는 스트림에는 ADTS를 쓴다(`As`로 명시 가능). macOS는 `purego`로 `AudioToolbox`(`AudioConverter`)를 호출해 **확인**했고(단일 공유 콜백 + `runtime.Pinner`, `afinfo`·`ffmpeg` 검증 포함), Windows는 COM으로 Media Foundation(`CLSID_AACMFTEncoder`, 44.1/48kHz)을 호출하며 Windows CI에서 **확인**했다. 그 외 플랫폼(Linux, 웹 등)은 `ErrUnsupported`를 돌려준다.

### 7.7 OS 네이티브 디코더 (`codec/native`)

순수 Go 디코더(`codec/wav`~`codec/aac`)의 결정성과 무-`Close` 계약을 건드리지 않고, OS가 내장한 디코더를 쓰고 싶을 때 선택하는 별도 패키지다. ALAC, AIFF, CAF, AC-3/E-AC-3, xHE-AAC, WMA 등 순수 Go 디코더가 다루지 않는 포맷 재생이나, AAC 소프트웨어 구현을 바이너리에 넣지 않으려는 앱을 위한 경로다.

- `Open(path)`과 `NewReader(r, Hint(...))` 모두 `ggau.Source`·`Seeker`·`Sized`와 **`io.Closer`**를 구현한다. OS 핸들을 쥐므로 `Close()`로 명시 해제해야 하며, 누락 시 대비로 `runtime.AddCleanup`도 건다.
- 3~8채널 파일은 스테레오로 다운믹스한다.
- **macOS (`AudioToolbox`)**: `purego`로 `ExtAudioFileOpenURL`(파일 직접 스트리밍)과 `AudioFileOpenWithCallbacks`+`ExtAudioFileWrapAudioFileID`(탐색 가능한 `io.ReadSeeker` 직접 스트리밍, 공유 콜백 2개)를 호출한다. MP3, AAC(LC/HE/HEv2), FLAC, Opus, Vorbis, ALAC, AIFF, CAF의 디코드·탐색을 **확인**했다.
- **Windows (`Media Foundation`)**: COM으로 `IMFSourceReader`(`MFCreateSourceReaderFromURL` / `CreateStreamOnHGlobal`+`MFCreateMFByteStreamOnStream`+`MFCreateSourceReaderFromByteStream`)를 전용 COM 스레드에서 호출한다. `MFAudioFormat_Float`(미지원 시 16비트 PCM fallback)으로 받고 3~8채널은 Go에서 다운믹스한다.
- **Linux, BSD, 웹**: 표준 OS 코덱 API가 없으므로 `ErrUnsupported`를 돌려준다.

## 8. 파형

- **파일:** 재생과 별개의 `Source`를 열어 백그라운드에서 여러 해상도의 min/max/RMS를 만들고 캐시한다. 화면은 확대 수준에 맞는 단계만 읽는다.
- **녹음 중:** 같은 구조에 이어 붙인다. 누락 구간도 자리를 차지해 파일과 시간축이 맞는다.
- **한계:** 가장 촘촘한 단계가 512프레임(약 10ms)이다. 이보다 확대하면 화면이 원본 샘플을 읽어 그려야 한다(`Clip.ReadFramesAt` 또는 `Source`).
- **레벨:** 오디오 쪽은 최신 peak과 RMS만 갱신한다. 화면이 읽는 주기와 무관하다.

## 9. ggui 연동

ggui 저장소의 선택 패키지 `github.com/ironpark/ggui/audio`(테스트 시계 동기화 도우미 `audio/audiotest`, 예제 `examples/audio`)로 구현했다. ggui 공개 API와 `ui/theme`만 사용하며, import하지 않는 앱은 오디오 코드를 링크하지 않는다.

```go
track := audio.NewController(b, eng, src) // b가 언마운트되면 정리
ui.Button("Play", track.Toggle)
ui.Slider(track.Progress(), 0, 1).Step(0).OnCommit(track.SeekProgress)
```

`Slider`의 범위는 만들 때 고정된다. 길이를 나중에 아는 소스가 있어 0부터 1까지의 비율을 쓴다.

상태 전달:

- 재생, 종료, 오류, 장치 변경은 `Port.Post`로 보낸다. 컴포넌트가 만든 것은 `Build.Port`, 앱이 만든 엔진은 `App.Port`를 쓴다.
- `Post`는 소유자가 사라지면 실행되지 않는다. 파일 마감 같은 작업을 여기에 의존하지 않는다.

화면 갱신:

- `Waveform`과 `LevelMeter`는 `Paint`에서 `ggui.Paced`를 부르고 스냅샷을 읽는다. 보이지 않으면 깨어나지 않는다. `PacedDecorative`는 `IdleMotion`에 멈추므로 쓰지 않는다.
- `Slider`는 스스로 다시 그리지 않는다. 컨트롤러가 재생 중이고 화면에 보일 때만 UI 소유 `State`를 갱신한다. `Host.OnFrame`은 매 프레임을 요구하므로 쓰지 않는다.
- 드래그하는 동안은 임시 값을 보이고 `OnCommit`에서 한 번 탐색한다.

수명:

- 언마운트할 때는 구독을 끊고 취소만 한다. 오래 걸리는 `Stop`은 UI 스레드 밖에서 한다.
- 앱이 만든 엔진과 플레이어는 창과 무관하게 유지한다. `IdleMotion`은 오디오를 멈추지 않는다.
- 세션은 `UI.Async`로 연다. 열린 직후 언마운트되면 `done`이 불리지 않으므로, `ggui/audio`의 도우미가 이때 세션을 닫는다.

그 밖에:

- `Host.Audio()`는 두지 않는다. keychain이라는 선례가 있지만, `Host`에 넣으면 모든 앱이 오디오 코드를 링크한다.
- 브라우저가 소리를 막은 상태는 `Blocked`로 노출하고, 사용자 입력 뒤 다시 시도한다.

## 10. 권한

- macOS의 `NSMicrophoneUsageDescription`은 `ggui.toml`의 `[macos.plist]`로 넣는다(`cmd/ggui/internal/build/macos.go`의 `PlistExtra` → `Info.plist` 병합 확인 완료). hardened runtime에서는 오디오 입력 entitlement도 필요하며 `macos.entitlements`로 지정한다.
- 권한 거부는 장치 없음과 다른 오류로 돌려준다.
- 권한 창에 답하지 않으면 계속 기다릴 수 있다. 여는 함수의 `ctx`로 취소하고, 취소한 뒤 늦게 열린 마이크는 바로 닫는다.
- 녹음과 통화를 시작할 때만 마이크를 연다. `New`와 장치 목록 조회는 권한 창을 띄우지 않아야 한다.

## 11. 테스트

- **결정적 테스트:** `ggautest` 엔진은 시계를 손으로 진행하고 출력 샘플을 돌려준다. 믹서, 램프, 리샘플러, 탐색, 장치 교체를 샘플 단위로 검사한다.
- **통화 모형:** 지연, 손실, 재정렬, 클럭 차이를 넣은 가상 네트워크로 지터 버퍼와 보정을 검사한다.
- **동시성:** 모든 공개 메서드를 섞어 부르며 `-race`로 돌린다. 막힌 `Source`와 `Sink`도 넣는다.
- **ggui:** 도우미가 `Probe.Advance`와 `ggautest`의 시계를 함께 진행한다. `Probe`는 ggau의 시계를 모른다.
- **장치 시험:** `GGAU_DEVICE_TEST=1`은 무음 재생을, `GGAU_MIC_TEST=1`을 더하면 마이크와 통화를 시험한다. 손으로 돌린다.
- **CI:** 세 OS에서 장치 없는 테스트를 돌린다. Linux는 가상 장치를 둔 PulseAudio, PipeWire, ALSA로 드라이버까지 시험한다.

## 12. 위험과 열린 질문

위험:

| 위험 | 대응 |
|---|---|
| 믹서 고루틴이 80ms 넘게 늦어 통화 음성이 빈다. | 스레드 고정과 QoS는 도움이 되지 않았다(A.5). 버퍼를 100ms까지 늘려 버티고, 부족하면 네이티브를 다시 검토한다. |
| 앱이 늘린 P까지 채워 콜백이 밀린다. | 통계로 알리고 문서에 적는다. |
| 저사양 기기와 Windows에서 결과가 다르다. | Windows 데스크톱에서는 문제가 없었다(A.7). 4코어급 기기와 실제 Linux에서 다시 잰다. |
| 블루투스 헤드셋에서 형식이 바뀌거나 AEC가 나빠진다. | 실제 헤드셋으로 확인한다. |

열린 질문:

1. 통화 중 기존 미디어를 세션 출력으로 옮길 것인가, 별도 출력에 둘 것인가? 옮긴다면 짧은 페이드를 허용한다. 끊김 없는 이동은 약속하지 않는다.
2. 상대방 음성까지 섞은 통화 녹음을 1차 범위에 넣을 것인가?
3. 재생 기본값 100ms가 효과음에 충분히 빠른가?
4. Linux에서 `filter.want=echo-cancel`을 요청하면 데스크톱 PulseAudio가 에코 제거 모듈을 스스로 불러온다. 더 많은 기기에서 AEC가 되지만 사용자의 소리 구성이 잠시 바뀐다. 선택 기능으로 넣을 것인가?

## 13. 단계와 검증 상태

1차 구현은 재생, 녹음, 통화, `voice`, `peaks`, WAV, `ggautest`를 세 OS에 담았다. 다음 표는 어디까지 실제로 돌려 봤는지다.

| | 재생 | 녹음 | 통화 입출력 | 에코 감소 | 장치 변경 |
|---|---|---|---|---|---|
| macOS (arm64) | 실제 장치 | 실제 장치 | 실제 장치 | 재측정 필요 | 가상 테스트만 |
| Windows (amd64) | 실제 장치 | 스테레오 믹스 | 스테레오 믹스 | 미확인 | 실행 전 |
| Linux | 가상 장치 | 가상 장치 | 가상 장치 | 미확인 | 가상 장치 |

"스테레오 믹스"는 마이크 대신 PC에서 나는 소리를 입력으로 쓴 것이다. "가상 장치"는 컨테이너 안의 실제 사운드 서버에 가상 스피커와 마이크를 붙인 것이다. macOS의 amd64는 빌드만 확인했다.

남은 일:

1. Windows에서 실제 마이크, 에코 제거, 장치 변경을 확인한다.
2. macOS의 에코 감소량을 다시 재고, 블루투스와 장치 변경을 확인한다.
3. 실제 Linux 기기와 4코어급 기기에서 재고, 두 기기 간 실제 통화를 해 본다.
4. ~~ggui에 `ggui/audio`를 만든다.~~ (`github.com/ironpark/ggui/audio`, `audio/audiotest`, `examples/audio` 구현 완료)
5. 브라우저(Chrome/Safari/Firefox) 실환경에서 WebAudio 재생·녹음을 수동 확인한다.

## 부록 A. 측정

공통 조건: macOS, Apple M5 Ultra 30코어, Go 1.27.5, 48kHz, 약 512프레임(10.7ms). 계산 부하는 양보하지 않는 정수 연산 고루틴이다. 고성능 장비 한 대에서 짧게 잰 합성 부하이므로 다른 환경을 대표하지 않는다.

### A.1 무음 출력의 콜백 마감

CoreAudio IOProc에서 콜백이 끝난 시각과 출력 마감의 차이, 건너뛴 샘플을 쟀다. 구성마다 8초다.

| P | 부하 고루틴 | GC/초 | 마감 여유 최소 | 마감 놓침 | 끊긴 시간 | 5ms 대기 고루틴의 최대 지연 |
|---|---|---|---|---|---|---|
| 30 | 없음 | 0 | 9.9ms | 0 | 0 | 1.2ms |
| 4 | 없음 | 0 | 11.5ms | 0 | 0 | 0.7ms |
| 4 | 계산 4개 | 0 | -2.6ms | 41 | 0.67초 | 34ms |
| 4 | 할당 4개 | 1272 | 9.9ms | 0 | 0 | 1.0ms |
| 30 | 할당 4개 | 1176 | 11.0ms | 0 | 0 | 1.2ms |
| 30 | 계산 30개 | 0 | -5.5ms | 15 | 0.33초 | 40ms |

P를 늘린 결과다. 부하는 계산 고루틴 30개다.

| P | 시간 | 마감 놓침 | 5ms 대기 고루틴의 최대 지연 |
|---|---|---|---|
| 30 | 5초 | 9 | 53ms |
| 31 | 5초 | 0 | 41ms |
| 32 | 5초 | 0 | 18ms |
| 34 | 5초 | 0 | 9ms |
| 32 | 45초 | 0 | 81ms |

### A.2 음성 처리 입출력

VPIO를 Go 콜백으로 돌렸다. 구성마다 6초다. P가 32일 때는 VPIO로 재지 않았다.

| P | 계산 고루틴 | 마감 놓침 | 출력과 입력에서 각각 끊긴 시간 |
|---|---|---|---|
| 30 | 없음 | 0 | 0 |
| 4 | 4 | 36 | 1.10초 |
| 30 | 30 | 11 | 0.55초 |
| 34 | 30 | 0 | 0 |
| 60 | 30 | 0 | 0 |

`AVAudioEngine`의 음성 처리는 P 4개에 계산 고루틴 4개, P 30개에 30개를 돌려도 끊기지 않았다. 480프레임을 요청해도 입력은 4,800프레임 단위로 왔고, 받을 때 이미 108~134ms가 지나 있었다.

### A.3 에코 감소

USB 마이크(Shure MV7)와 Mac Studio 내장 스피커로 6초짜리 합성 음성을 재생하고, 마이크 신호에서 재생음과 일치하는 성분만 골랐다. 우회와 켬을 번갈아 두 번 쟀다.

| 음성 처리 | 재생음 성분 | 우연히 나오는 수준 |
|---|---|---|
| 우회 | -71.2 / -73.6 dBFS | -78.0 / -80.1 dBFS |
| 켬 | -87.8 / -85.1 dBFS | -83.1 / -82.5 dBFS |

**다시 재야 한다.** 구현하면서, 에코 제거를 우회하면 512프레임 설정에서 마이크 소리의 3분의 1이 빠지는 문제를 찾았다. 우회한 쪽의 값이 영향을 받았을 수 있다. 지금 드라이버는 10ms 단위로 설정해 이 문제를 피한다.

켠 뒤의 값은 우연 수준 아래라 실제 크기를 알 수 없다. 우연 수준을 기준으로 하면 감소량은 약 9~12dB 이상이다. 에코 자체가 작은 배치였고, 큰 음량, 노트북, 동시 발화는 재지 않았다.

### A.4 Opus

`pion/opus`를 영어와 한국어 합성 음성 36초로 쟀다. 모노, 20ms 프레임이다.

| 항목 | 결과 |
|---|---|
| 인코드 | 중앙값 60~69µs, p99 103µs 이하, 할당 0 |
| 디코드 | 중앙값 14~16µs, 할당 0 |
| 손실 은닉 | 중앙값 65~72µs |
| 호환 | libopus가 오류 없이 디코드했고, 원음과의 거리가 Go 디코더와 같았다. |

원음과의 로그 스펙트럼 거리(dB)다. 낮을수록 가깝지만 청취 품질 점수는 아니다. 실제 음성과 소음 환경은 재지 않았다.

| 비트레이트, 복잡도 | pion | libopus voip | libopus audio | pion, 손실 5% |
|---|---|---|---|---|
| 24k, 5 | 2.04~2.08 | 1.81~1.83 | 1.49 | 2.83~2.85 |
| 32k, 5 | 1.53~1.56 | 1.55~1.57 | 1.19~1.20 | 2.33~2.38 |
| 32k, 10 | 1.53~1.56 | 1.46~1.47 | 1.42~1.46 | 2.33~2.38 |
| 48k, 10 | 1.04~1.07 | 1.12~1.13 | 1.07~1.11 | 1.93~2.01 |

음악 파일로 `codec/opus`의 출력을 libopus의 float 출력과 비교했다. 스테레오 음악 171개에서 40초씩이며 x86-64에서 쟀다. 신호 대 오차 비가 모두 136dB 이상이었고, 파일 전체의 길이도 모두 같았다.

AAC는 `codec/aac`의 출력을 FFmpeg의 float 출력과 비교했다. 실제 `.m4a` 파일 45개(AAC-LC, 44.1kHz와 48kHz, 전체 길이)에서 신호 대 오차 비가 모두 135dB 이상이었다. 41개는 길이도 같았고, 4개는 파일에 적힌 끝에 맞춰 15~600프레임 짧다. HE-AAC와 v2는 짧은 시험 파일 4개에서 92~133dB였다.

### A.5 믹서 고루틴의 우선순위

통화 믹서와 같은 5ms 대기 반복을 20초씩 세 번 쟀다. P는 32, 계산 고루틴은 30개이고 다른 작업이 함께 돌아 값이 흔들린다.

| 방식 | 회차별 최대 지연 | 10ms를 넘긴 횟수 |
|---|---|---|
| 일반 고루틴 | 14 / 9 / 19ms | 4 / 0 / 1 |
| OS 스레드에 고정 | 74 / 43 / 36ms | 13 / 11 / 11 |
| 고정하고 QoS를 올림 | 80 / 61 / 31ms | 35 / 18 / 9 |
| 고정하고 `usleep`으로 대기 | 10 / 10 / 5ms | 0 / 1 / 0 |

`usleep`은 조금 나아 보이지만 차이가 뚜렷하지 않고 일찍 깨울 수 없어 쓰지 않는다.

### A.6 음성 수신 시뮬레이션

가상 네트워크에서 180초씩 쟀다. 지연은 가장 빨리 도착한 패킷 기준이며 장치와 코덱의 지연은 빠져 있다.

| 네트워크 | 평균 지연 | 최대 지연 | 늦은 패킷 | 은닉한 시간 |
|---|---|---|---|---|
| 일정함 | 23ms | 23ms | 0 | 0 |
| 지터 20ms | 38ms | 38ms | 0 | 0 |
| 지터 60ms | 74ms | 74ms | 0 | 0 |
| 손실 5% | 24ms | 24ms | 0 | 9.3초 |
| 10초마다 150ms 멈춤 | 33ms | 154ms | 57 | 2.0초 |

클럭 차이가 ±500ppm까지 나도, 말 사이에 쉬는 틈이 있든 없든 30분 동안 끊김과 손실이 없었다. 처음 5분은 추정이 덜 되어 음높이가 그 차이만큼 어긋난다. 통화 도중 지터가 20~60ms로 커지면 알아채는 2분 동안 최대 13번 끊기고 그 뒤로는 끊기지 않았다. 실제 Opus를 거친 지연은 23.5ms였고, CELT 패킷에는 할당하는 메모리가 없다. SILK와 하이브리드 패킷은 `pion/opus`가 디코드하면서 패킷마다 열 번에서 스무 번쯤 할당한다.

### A.7 Windows

Windows 11 빌드 26300, Threadripper PRO 7965WX(48스레드), Go 1.27.1에서 쟀다. 부하는 계산 고루틴 48개다.

| 항목 | 한가할 때 | 부하 |
|---|---|---|
| 재생 큐에 남은 최소량, 버퍼 100ms | 90ms | 90ms |
| 재생 큐에 남은 최소량, 버퍼 50ms | 40ms | 40ms |
| 재생 지연, 버퍼 100ms | 119~121ms | 118~121ms |
| 통화 4초의 출력 끊김 | 2번 모두 0회 | 4번 중 1번에서 5ms |

- 가상 스피커와 Realtek 출력에서 재생했다. 재생 스레드는 장치 주기(10ms)보다 늦지 않았다.
- 스테레오 믹스 녹음은 18번 중 17번 정상이었다. 켠 직후의 첫 녹음은 시작이 늦어 시각이 36ms 튀었지만 빠진 소리는 없었다.
- 통화를 여는 데 20~70ms가 걸렸고 출력 지연은 약 50ms였다.
- 장치가 열린 채로 다시 재생하면 큐가 무음으로 먼저 차서 100ms 늦을 수 있었다. 첫 소리가 준비될 때까지 최대 100ms 기다린 뒤 장치를 켜도록 고쳤고, 10번 모두 고르게 시작했다.
- 스트림을 750번 열고 닫는 동안 핸들이 77개 늘었고 마지막 150번에는 늘지 않았다. COM만 쓰는 프로그램도 스레드가 늘 때 비슷하게 늘었다.

### A.8 잡음 제거

영어와 한국어 합성 음성(espeak-ng)에 잡음을 섞어 `voice/denoise`에 넣고, 원음과의 차이가 원음보다 얼마나 작은지 쟀다. 클수록 원음에 가깝다. 실제 녹음과 청취 품질은 재지 않았다.

| 잡음 | 0dB로 섞음 | 10dB | 20dB |
|---|---|---|---|
| 백색 | 11.1~11.5 | 15.1~15.5 | 15.5~17.2 |
| 낮은 팬 소리와 118Hz | 9.4~9.8 | 13.7~14.1 | 15.2~16.7 |
| 짧은 타격음, 초당 8번 | 12.6~13.5 | 14.6~15.8 | 15.3~17.1 |

잡음이 없는 원음도 13.2~15.9dB만큼 달라지므로, 조용한 곳에서는 끄는 편이 원음에 가깝다. 목소리의 크기는 0.6dB 넘게 변하지 않았다. 1초를 처리하는 데 ARM 서버(Neoverse) 코어 하나에서 30ms쯤 걸렸고 할당은 없었다. 무음이 이어지는 동안에는 신경망이 쉰다. 벡터 명령(AVX2, ARMv8.2의 내적)이 없는 CPU에서는 몇 배가 걸리고, js/wasm에서는 0.5초를 넘어 통화에 쓰기 어렵다.

[win-aec]: https://learn.microsoft.com/en-us/windows/win32/api/audioclient/nf-audioclient-iacousticechocancellationcontrol-setechocancellationrenderendpoint
[win-fx]: https://learn.microsoft.com/en-us/windows/win32/api/audioclient/nn-audioclient-iaudioeffectsmanager
[pw-aec]: https://docs.pipewire.org/page_module_echo_cancel.html
[sonora]: https://docs.rs/crate/sonora/0.1.0
[apm]: https://pkg.go.dev/github.com/CoyAce/apm
[rnnoise-go]: https://github.com/VoiceBlender/rnnoise-go
