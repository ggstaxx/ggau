# ggau

Audio playback, recording and voice calls for Go, without cgo.

- **macOS**: CoreAudio. **Windows**: WASAPI. **Linux**: PulseAudio, PipeWire or ALSA. **Browser (`js/wasm`)**: WebAudio (playback & recording).
- Players with seek, seamless loops, fades, mute, state callbacks and buses;
  recording to any sink; level meters.
- Calls with the system's echo cancellation, Opus, a jitter buffer and clock
  correction. The network is up to the app.
- Pure-Go decoders for WAV, FLAC, MP3, Ogg Vorbis, Ogg Opus, and AAC, plus an
  OS-native decoder (`codec/native` via macOS AudioToolbox and Windows Media
  Foundation); writers for WAV, Ogg Opus (pure Go), and AAC (`.m4a`/`.aac` via
  macOS AudioToolbox and Windows Media Foundation).
- Waveform data for drawing, and virtual devices for tests.

ggau is new and its API may change. BSD builds with a null backend (no devices yet).

```go
eng := ggau.New(ggau.Config{})
defer eng.Close()

f, err := os.Open("song.wav")
src, err := wav.NewReader(f)
p := eng.NewPlayer(src)
p.Play()
<-p.Done()
```

Recording:

```go
rec, err := eng.Record(ctx, wav.NewWriter(f), ggau.RecordConfig{})
time.Sleep(5 * time.Second)
stats, err := rec.Stop()
```

`RecordConfig{Source: ggau.Playback}` records what a speaker plays instead of a
microphone, on Windows and on Linux with PulseAudio or PipeWire.

`ggau.Tee` records to several sinks at once, such as a file and a waveform.
`rec.Done()` and `rec.Err()` tell when and why a recording ended by itself.

A call:

```go
call, err := eng.OpenSession(ctx, ggau.SessionConfig{})
defer call.Close()

mic, err := call.Record(ctx, voice.NewSender(voice.SenderConfig{}, sendToNetwork))
peer := voice.NewReceiver(voice.ReceiverConfig{}) // peer.Push(packet, arrived)
call.NewPlayer(peer).Play()
<-call.Done() // closed, or the devices are gone: call.Err()
```

| Package | |
|---|---|
| `ggau` | engine, players, recorders, sessions, devices |
| `codec/wav` | WAV reader and writer |
| `codec/flac` | FLAC reader |
| `codec/mp3` | MP3 reader |
| `codec/vorbis` | Ogg Vorbis reader |
| `codec/opus` | Ogg Opus reader and writer |
| `codec/aac` | AAC reader and writer for `.m4a` and `.aac` |
| `codec/native` | OS-native decoder (macOS AudioToolbox, Windows Media Foundation) |
| `voice` | Opus packets to and from a session |
| `voice/denoise` | takes noise out of recorded speech |
| `peaks` | waveforms at every zoom level |
| `ggautest` | virtual speakers, microphones and time |

On macOS an app needs `NSMicrophoneUsageDescription` to record.

The design is in [docs/design.md](docs/design.md) (Korean). The drivers contain
code from [Oto](https://github.com/ebitengine/oto); see [FORK.md](FORK.md).
