# Streaming Flow & Latency Engineering

End-to-end audio flow from AirPlay sender to Sonos S2 speaker, covering transcoding, the HTTP/1.0 circular replay cache, startup latency optimizations, and bidirectional volume/playback control.

## 1. End-to-End Sequence

```mermaid
sequenceDiagram
  participant C as AirPlay Client
  participant AP as AirPlay 2/1 Server + Session
  participant Dec as Decoder (ffmpeg / ALAC / PCM)
  participant Enc as Encoder (FLAC / WAV)
  participant HS as httpstream (HTTP/1.0, 2 MiB Cache)
  participant B as bridge.Manager + ActionQueue
  participant S as Sonos S2 Player

  C->>AP: SETUP (negotiate ports + keys)
  AP->>HS: Bind ephemeral HTTP pull port
  C->>AP: Send first audio packet(s)
  AP->>Dec: Decrypt + decode to 16-bit PCM
  Dec->>Enc: Encode FLAC (default) or WAV
  Enc->>HS: Write encoded bytes into 2 MiB circular cache
  AP-->>B: Emit EventPlay(httpPort)
  B->>S: SOAP SetAVTransportURI("http://<hostIP>:<httpPort>/stream-<seq>.<ext>")
  B->>S: SOAP Play
  S->>HS: HTTP/1.0 HEAD (optional probe)
  HS-->>S: 200 OK (Content-Type: audio/flac, no Content-Length)
  S->>HS: HTTP/1.0 GET (or Range: bytes=N-)
  HS-->>AP: onFirstGET() wakes drain loop
  HS-->>S: Continuous audio stream (200 OK or 206 Partial Content)
  C->>AP: SET_PARAMETER (volume / DMAP metadata)
  AP-->>B: EventVolume / EventMetadata
  B->>S: SOAP SetVolume (scaled for group)
  S-->>B: GENA LastChange Master volume
  B-->>AP: NotifyVolume (if outside 1000 ms echo window)
  C->>AP: FLUSH / TEARDOWN
  AP->>HS: ResetCache() / Close()
  AP-->>B: EventFlush / EventStop
  B->>S: SOAP Stop
```

## 2. Decode & Encode Pipeline (`internal/codec`)

### Input Decoders

| Input Format | Protocol / Stream | Decoder | Notes |
| --- | --- | --- | --- |
| **AAC-LC** | AP2 Type 103 (`ct=3`/`4`) | `internal/codec/ffmpeg.AACDecoder` | Prepends 7-byte MPEG-4 ADTS header per frame (`BuildADTSHeader`), pipes to external `ffmpeg` subprocess, reads 16-bit stereo PCM asynchronously on a dedicated goroutine (`DefaultPCMChannelCap = 64`). |
| **ALAC** | AP1, AP2 Type 96 & 103 (`ct=2`) | `internal/codec/alac.Decoder` | Pure-Go 16-bit ALAC decoder using a 4-byte padded bitreader. Zero external subprocesses. |
| **PCM** | AP1, AP2 Type 96 & 103 (`ct=1`) | Pass-through | Direct 16-bit little-endian interleaved stereo PCM. |

#### Why no GPU hardware acceleration for `ffmpeg`?

`airsonos` only uses `ffmpeg` for stereo 44.1 kHz **AAC-LC** audio decoding. Linux `ffmpeg` hwaccels (VAAPI, QSV, NVDEC, V4L2-M2M) only accelerate video codecs; there is no GPU hardware decoder for AAC. Software AAC decoding already uses CPU SIMD (`SSE`/`AVX` on `amd64`, `NEON` on `arm64`) and consumes minimal CPU even on a Raspberry Pi.

#### FFmpeg subprocess hygiene

- Spawned with `Setpgid: true` so `Reset()` / `Close()` sends `SIGKILL` to `-pid` (the entire process group) after stdin close + `250ms` `WaitDelay`. On Linux, `/bin/sh` (`dash`) does not forward kills to grandchild processes, which otherwise leak pipes and hang `cmd.Wait()`.
- `stdout` is drained in a dedicated goroutine so `ffmpeg` never deadlocks on a full pipe; `stderr` is capped at `4096` bytes (`MaxStderrBytes`).

### Output Encoders

| Codec Spec (`-c` / `codec:`) | MIME / `protocolInfo` | Notes |
| --- | --- | --- |
| `flac` (default, optional `flac:<level>/<blocksize>`, blocksize `1152..16384`) | `audio/flac` / `http-get:*:audio/flac:*` | Pure-Go streaming FLAC encoder (`CONSTANT`/`FIXED 0–4`, mid-side stereo, CRC-8/16). Lower LAN bandwidth (~0.8 Mbps). |
| `wav` | `audio/wav` / `http-get:*:audio/wav:*` | Streaming 44-byte RIFF/WAVE header + raw PCM16LE. Skips FLAC CPU cost at slightly higher LAN bandwidth (~1.4 Mbps). |

## 3. HTTP/1.0 Pull Server & Circular Replay Cache (`internal/httpstream`)

Sonos pulls audio over HTTP/1.0 from `http://<hostIP>:<httpPort>/stream-<seq>.<ext>`:

- **2 MiB circular buffer** (`CacheSize = 2 * 1024 * 1024`) stores the most recent encoded bytes.
- **`HEAD` requests**: Return `200 OK` with `Content-Type` and **no** `Content-Length`, and do **not** trigger `onFirstGET()`.
- **`GET` without `Range`**: If `total <= CacheSize`, replays from byte `0` (so Sonos always receives the stream header); otherwise starts at the live tail (`total`).
- **`GET` with `Range: bytes=<offset>-`**: Returns `206 Partial Content` with `Content-Range: bytes <cursor>-<total>/*`, clamping `cursor` into `[oldest, total]`.
- **Slow-reader overrun protection**: If `cursor < total - CacheSize`, `readChunk` advances `cursor` to `oldest` and increments `airsonos_http_stream_buffer_overruns_total`.
- **Non-blocking producer writes**: `readChunk` copies bytes into a caller-owned `16 KiB` buffer under `s.mu`, releases `s.mu`, and then calls TCP `conn.Write`. A slow or disconnected Sonos player never stalls `Write()`.
- **Consumer replacement**: A new `GET` connection cleanly closes and waits for any prior consumer goroutine before taking over.
- **`ResetCache()`**: On non-silence `FLUSH`, disconnects the active consumer, resets `total = 0` and `gotFirst = false`, so the next `GET` gets a fresh FLAC/WAV header.

> **Testing gotcha**: If writing a test for `Range: bytes=0-` after overflow followed by a live write, drain the retained `CacheSize` bytes *before* calling `hs.Write(livePayload)`. Otherwise `hs.Write` can advance `oldest` before the server goroutine enters `readChunk`, causing overrun protection to skip those bytes legitimately.

## 4. Startup Latency Engineering (~4s → ~1.5s)

Initial end-to-end AirPlay 2 → Sonos playback had ~4 seconds of delay before audio started. Profiling identified three causes that were fixed to bring startup down to **~1.5 seconds** (near Sonos's own ~1–1.5s HTTP prebuffer floor):

1. **Lowered default HTTP latency pad**: Changed `common.latency` default from `"1000:2000"` to `"1000:0"`. Users on lossy Wi-Fi experiencing underruns can raise the second value (e.g., `"1000:500"` or `"1000:2000"`).
2. **Realtime UDP burst & immediate wakeup (`internal/airplay2/realtime.go`)**:
   - `drainLoop` bursts already-queued real frames with `waitDur = 0` instead of pacing them one frame at a time while Sonos is waiting to fill its buffer (pause and `httpFill` empty silence remain paced).
   - Added `wakeCh` / `wakeDrain()` triggered by `onFirstHTTPGET` and newly decoded frames so the drain loop does not sleep through initial playback.
   - **Skip silent prefill for FLAC**: `CONSTANT` silent FLAC frames compress to ~18 bytes each, which do not fill Sonos's byte-based HTTP prebuffer and only prepend dead silence before real music.
3. **Buffered TCP initial burst (`internal/airplay2/buffered.go`)**:
   - Added `initialBufferedBurst` (`1500ms`) so newly started Type 103 streams push an initial window quickly into Sonos's buffer, and reset `streamGen` on non-silence `FlushBuffered`.

## 5. Bidirectional Control & Volume Echo Suppression

- **1000 ms echo suppression (`internal/bridge/manager.go`)**:
  - When Sonos reports a volume change via GENA (`HandleGENANotify`), `Manager` records `VolumeStampRx` and drops echoed AirPlay updates within `1000ms` (`volumeEchoWindow`).
  - Conversely, when AirPlay sets volume (`HandleRAOPVolume`), `Manager` records `VolumeStampTx` and ignores echoed GENA notifications within `1000ms`.
- **`float64` group volume scaling (`internal/sonos/topology.go`)**: Coordinator volume changes scale member speakers proportionally in `float64` so quiet speakers do not quantize down and get stuck at `0`.
- **`ExpectStop`**: When AirSonos sends `SOAP Stop` itself, it sets `ExpectStop` so the resulting Sonos `STOPPED` poll result does not emit a redundant stop feedback command back to AirPlay.
- **`--noflush` / `common.flush: false`**: Lets users ignore AirPlay `FLUSH` / `FLUSHBUFFERED` commands if a sender flushes aggressively during track transitions.
