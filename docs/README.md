# AirSonos Technical Documentation

Reference documentation for developers and contributors forking, debugging, or extending **AirSonos** (`cmd/airsonos`). Covers architecture, wire protocols, streaming internals, and practical findings from live macOS, iOS, Linux, and Sonos S2 testing.

## Documentation Map

| Document | Contents |
| --- | --- |
| [architecture.md](architecture.md) | Package layout, system diagram, concurrency & lock-ordering invariants, config precedence, networking, and observability (`:9490`). |
| [airplay1.md](airplay1.md) | Lightweight AirPlay 1 (RAOP) spec as implemented: mDNS, RTSP/1.0, RSA-OAEP + AES-128-CBC, RTP/NTP UDP, and DACP feedback. |
| [airplay2.md](airplay2.md) | Lightweight AirPlay 2 spec as implemented: dual mDNS, feature bitmask, HAP transient pairing, FairPlay SAPv3, Type 103/96 audio, and **live experimental notes** (Bit 41 PTP, Bit 26 speaker icon split, macOS `lo0`/hostname quirks). |
| [streaming-flow.md](streaming-flow.md) | End-to-end sequence diagram, AAC/ALAC/PCM → FLAC/WAV transcoding pipeline, HTTP/1.0 2 MiB circular cache, **startup latency tuning (~4s → ~1.5s)**, and volume echo suppression. |
| [sonos.md](sonos.md) | Lightweight Sonos S2 spec: SSDP discovery, `swGen >= 2` gate, `ZoneGroupTopology`, UPnP SOAP 1.1 & DIDL-Lite, GENA eventing, and Sonos HTTP pull quirks. |

## High-Level Data Flow

```text
AirPlay 2 / AirPlay 1 Client (iOS / iPadOS / macOS)
  │
  │  AP2: mDNS (_airplay._tcp + _raop._tcp) → HAP Transient Pairing → FairPlay SAPv3 (/fp-setup)
  │       → Encrypted RTSP/plist → Type 103 (TCP AAC-LC/ALAC/PCM) or Type 96 (UDP ALAC/PCM)
  │  AP1: mDNS (_raop._tcp) → RTSP/1.0 (TCP) → RTP/ALAC (UDP AES-128-CBC)
  ▼
internal/airplay2 (or internal/raop) + internal/codec + internal/httpstream
  │  Decrypts audio → decodes AAC-LC (ffmpeg pipe) / ALAC / PCM → encodes FLAC (default) or WAV
  │  Serves continuous HTTP/1.0 stream backed by a 2 MiB circular Range cache
  │  Emits EventStream / EventPlay / EventFlush / EventPause / EventStop / EventVolume / EventMetadata
  ▼
internal/bridge + internal/sonos
  │  Serializes UPnP SOAP actions (SetAVTransportURI / Play / Stop / SetVolume) via ActionQueue
  │  Tracks ZoneGroupTopology (coordinator vs slave) and GENA RenderingControl notifications
  │  Forwards Sonos stop/pause/volume changes via AP2 Encrypted Event Channel or AP1 DACP
  ▼
Sonos S2 Player (pulls audio via HTTP GET /stream-<seq>.<ext>)
```

## Core Design Constraints

1. **Pure-Go production builds (`CGO_ENABLED=0`)**: All release binaries and Docker images are statically compiled without cgo. Only `go test -race` uses `CGO_ENABLED=1` on Linux/CI. AirPlay 2 AAC-LC decoding uses an external `ffmpeg` subprocess pipe rather than linking `libavcodec`.
2. **Sonos S2 only (`swGen >= 2`)**: Devices missing `<swGen>`, reporting `swGen < 2`, lacking `MediaRenderer`, or missing `AVTransport` / `RenderingControl` / `ZoneGroupTopology` control URLs are ignored.
3. **Single-room AirPlay 2 pacing (no `nqptp`, no root, no UDP 319/320)**: AirSonos advertises AirPlay 2 buffered audio and PTP capability bits so Apple senders deliver the 32-byte stream key (`shk`), then paces single-room playback locally without a PTP daemon. AirPlay 2 multi-room grouping is unsupported; Sonos-native speaker groups remain synchronized through Sonos coordinator replication.
4. **LAN L2 networking**: SSDP (`239.255.255.250:1900`), mDNS (`224.0.0.251:5353`), Sonos HTTP pull streams, and GENA callbacks require direct LAN reachability. On Linux, use Docker `network_mode: host` (or `macvlan`); on macOS, run the native binary instead of Docker Desktop.

## Quick Verification Commands

```bash
make check          # gofmt check + CGO_ENABLED=0 go vet + CGO_ENABLED=1 go test -race -count=1 ./...
make build-all      # native, linux/arm64, linux/amd64, and darwin/arm64 (all CGO_ENABLED=0)
make docker-build   # local multi-stage Alpine image with bundled ffmpeg
```
