# AGENTS.md — AirSonos (`cmd/airsonos`)

Guide for AI agents and developers working in this pure-Go repository (`CGO_ENABLED=0`). Covers package layout, build/test commands, threading/locking invariants, and Sonos/AirPlay protocol conventions.

---

## 1. Project Overview

**AirSonos** (`airsonos`) is a pure-Go **AirPlay 2 (default)** and **AirPlay 1 (RAOP)** → **Sonos S2** (`swGen >= 2`) bridge for **Linux and macOS**. Each standalone Sonos S2 player or group coordinator is advertised as a virtual AirPlay speaker; grouped slaves are suppressed while grouped.

**Core data flow**:
```
AirPlay 2 / AirPlay 1 Client
  │  AP2: mDNS (_airplay._tcp + _raop._tcp) + HAP Transient Pairing + FairPlay SAPv3 (/fp-setup) + Encrypted RTSP/plist
  │       + Buffered TCP (Type 103: AAC-LC/ALAC) or Realtime UDP (Type 96: ALAC/PCM) + single-room pacing
  │  AP1: mDNS (_raop._tcp) + RTSP/1.0 (TCP) + RTP/ALAC (UDP AES-128-CBC)
  ▼
internal/airplay2 (or internal/raop) + internal/codec + internal/httpstream
  │  AP2: Decrypts ChaCha20-Poly1305 → decodes AAC-LC (ffmpeg CLI pipe) / ALAC / PCM → FLAC or WAV
  │  AP1: Decrypts AES-128-CBC → decodes ALAC → FLAC or WAV
  │  Serves continuous HTTP/1.0 audio stream with 2 MiB circular Range cache (internal/httpstream)
  │  Emits EventStream / EventPlay / EventFlush / EventPause / EventStop / EventVolume / EventMetadata
  ▼
internal/bridge + internal/sonos
  │  Translates events → UPnP SOAP (SetAVTransportURI / Play / Stop / SetVolume)
  │  Monitors ZoneGroupTopology (coordinator vs slave) + GENA RenderingControl events
  │  Forwards Sonos stop/pause/volume feedback via AP2 Encrypted Event Channel or AP1 DACP
  ▼
Sonos S2 Player (pulls audio via HTTP GET)
```

---

## 2. Repository Layout

```
airsonos/
├── .github/
│   ├── dependabot.yml          # Weekly dependency updates (7-day cooldown)
│   └── workflows/
│       ├── ci.yml              # Build, vet, race test, and Docker smoke check
│       ├── dependabot-automerge.yml # Auto-merge non-security Dependabot PRs
│       ├── pr-title.yml        # Conventional Commits PR title check
│       └── release-please.yml  # Release Please, monthly auto-release, GHCR images & release binaries
├── cmd/airsonos/
│   ├── main.go                 # CLI flags (-p, --ffmpeg, -i discovery, etc.), fail-fast ffmpeg check, console
│   └── main_test.go            # CLI fail-fast and flag tests
├── internal/
│   ├── airplay2/
│   │   ├── hap/                # Transient HAP pairing (SRP-6a, pair-verify, EncryptedConn ChaCha20-Poly1305)
│   │   ├── server.go           # Concurrent RTSP/HTTP server, encryption upgrade, session preemption
│   │   ├── fairplay.go         # Pure-Go FairPlay SAPv3 POST /fp-setup Stage 1 & Stage 2 responder
│   │   ├── info.go / plist.go  # Binary plist /info, SETUP 1/2, SETRATEANCHORTIME, FLUSHBUFFERED, TEARDOWN
│   │   ├── rtsp.go             # RTSP/HTTP request/response parser + dB volume helpers
│   │   ├── ntp.go              # Optional per-session UDP NTP responder (Phase 1 also accepts PTP/None)
│   │   ├── audio_crypto.go     # ChaCha20-Poly1305 audio payload decryptor (shk)
│   │   ├── buffered.go         # Type 103 Buffered TCP receiver, 512-pkt queue, 44.1 kHz pacer, flush reset
│   │   ├── realtime.go         # Type 96 Realtime UDP receiver, 2048-frame ring buffer, 0x55 NACK
│   │   └── event.go            # Encrypted reverse TCP event channel (play/pause/stop/volume)
│   ├── bridge/
│   │   ├── manager.go          # Discovery/topology coordinator, 1000ms echo window
│   │   ├── speaker.go          # Dual-stack liveSpeakerFactory & AirPlay 1/2 adapters
│   │   └── manager_test.go     # Mocked SOAP/Speaker & dual-stack adapter tests
│   ├── codec/
│   │   ├── codec.go            # StreamEncoder interface + ParseSpec (flac, wav)
│   │   ├── alac/               # Pure-Go 16-bit ALAC decoder (4-byte padded bitreader)
│   │   ├── ffmpeg/             # External ffmpeg CLI pipe AAC-LC decoder (CheckBinary, ADTS, AACDecoder)
│   │   ├── wav/                # Streaming 44-byte RIFF/WAVE encoder
│   │   └── flac/               # Pure-Go streaming FLAC encoder (CONSTANT/FIXED 0-4, mid-side, CRC-8/16)
│   ├── config/
│   │   └── config.go           # YAML config loader/saver (config.yaml), protocol/ffmpeg_path, precedence
│   ├── dmap/
│   │   └── dmap.go             # Recursive DMAP metadata parser (minm/asar/asal)
│   ├── httpstream/
│   │   └── httpstream.go       # Shared HTTP/1.0 server + 2 MiB circular cache (HEAD, Range: bytes=N-)
│   ├── mdns/
│   │   ├── mdns.go             # Dual _airplay._tcp + _raop._tcp advertisement (63-byte UTF-8 truncation) & _dacp._tcp
│   │   └── identity.go         # Deterministic Ed25519 keypair & RFC 4122 v5 UUID derivation
│   ├── raop/                   # Preserved AirPlay 1 fallback (crypto, dacp, dmap alias, server, streamer)
│   ├── telemetry/              # Prometheus /metrics, /healthz HTTP server, HTTP/SOAP/GENA & player collectors
│   └── sonos/
│       ├── discovery.go        # SSDP ZonePlayer:1 search/parse & S2 description gate (swGen >= 2)
│       ├── soap.go             # UPnP SOAP 1.1 client, XML-escaped BuildDIDL, serialized ActionQueue
│       ├── topology.go         # ZoneGroupState parser & float64 group volume scaling
│       └── gena.go             # GENA HTTP callback server, LastChange Master volume parser, SUBSCRIBE/RENEW
├── assets/                     # Project logo SVG (logo.svg)
├── docs/                       # Architecture, AirPlay 1/2, streaming flow, and Sonos S2 docs
├── LICENSE                     # MIT License (as-is, no contributions accepted)
├── plans/                      # Implementation plans
├── Makefile                    # Pure-Go build, cross-compile, format, vet, and test targets
├── Dockerfile                  # Multi-stage Alpine image with static binary, ffmpeg, OCI labels
├── docker-compose.yml          # Linux host-networked (and optional macvlan) Compose setup
├── release-please-config.json  # Release Please configuration (Go, single package)
├── .release-please-manifest.json # Release Please version manifest
├── go.mod / go.sum             # Pure-Go deps (yaml.v3, brutella/dnssd, brutella/hap, howett.net/plist, x/crypto)
├── airsonos.service            # Sample Linux systemd unit
└── bin/                        # Compiled binaries (gitignored)
```

---

## 3. Building & Testing

1. **Run all unit and boundary tests with the race detector**:
   ```bash
   CGO_ENABLED=1 go test -race ./...
   ```
   *(The Go race detector requires cgo on Linux; loopback TCP/UDP and live LAN tests require unrestricted local socket access. All production builds remain `CGO_ENABLED=0`.)*

2. **Build pure-Go binaries (`CGO_ENABLED=0`)**:
   ```bash
   # Native (macOS / Linux)
   CGO_ENABLED=0 go build -o bin/airsonos ./cmd/airsonos

   # Linux cross-compile from macOS
   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/airsonos-linux-arm64 ./cmd/airsonos
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/airsonos-linux-amd64 ./cmd/airsonos
   ```

3. **Live Sonos S2 discovery smoke check**:
   ```bash
   ./bin/airsonos -i /tmp/config.yaml -d debug
   ```

---

## 4. Key Invariants & Conventions

1. **Sonos S2 Only**: `sonos.ParseDescriptionXML` rejects devices without `MediaRenderer`, `swGen < 2` (or missing `<swGen>`), or missing `AVTransport` / `RenderingControl` / `ZoneGroupTopology` control URLs. Always prefer `ZoneName` / `RoomName` over Sonos `friendlyName` for speaker display names.
2. **AirPlay 2 Concurrent RTSP, Single-Room Pacing & Pairing**: `internal/mdns` advertises Bit 40 (`FeatureBufferedAudio`) and Bit 41 (`FeaturePTP`) ON (`0x445E4A00,0x1C340` default, with Bit 26 `FeatureAudioAES128MFiSAPv1` ON for `icon: speaker`) with `gid`/`igl`/`gcgl` so macOS/iOS negotiates AirPlay 2 WHA and delivers the 32-byte `shk` stream key in `SETUP Phase 2`. Picker icon is configurable globally or per device via `icon: speaker|homepod|airplay` / `--icon` (mapped by `mdns.AirPlay2IdentityForIcon`). For `icon: speaker`, mDNS and post-auth (`encrypted=true`) `GET /info` advertise Bit 26 ON for the Hi-Fi speaker icon, while pre-auth (`encrypted=false`) `GET /info` clears Bit 26 so macOS/iOS negotiates FairPlay `/fp-setup` instead of hardware MFi `/auth-setup`. `SETUP Phase 1` accepts `PTP` (without `nqptp` or UDP 319/320, pacing single-room playback locally; AirPlay 2 multi-room grouping/sync is unsupported), `NTP`, and `None`. `internal/mdns` uses `FormatAirPlayHost` and includes `lo0` on macOS so local mDNS A/AAAA resolution succeeds immediately. `internal/airplay2.Server` spawns one goroutine per TCP connection so `/info` probes never disrupt an active stream; `SETUP` preemption closes any replaced session outside `s.mu`. Always parse `/pair-setup` and `/pair-verify` bodies as TLV8 regardless of `Content-Type`, and handle FairPlay SAPv3 `POST /fp-setup` via `fairplay.go`.
3. **FFmpeg Subprocess Lifecycle (`CGO_ENABLED=0`)**: `internal/codec/ffmpeg.AACDecoder` drains `stdout` asynchronously in a dedicated goroutine to prevent pipe deadlock, caps `stderr`, and reaps child processes cleanly via `pipeWG.Wait()` + `cmd.Wait()` with `SIGKILL` fallback on `Reset()` and `Close()`. `cmd/airsonos` fails fast at startup via `ffmpeg.CheckBinary` whenever `cfg.UsesAirPlay2()` is true.
4. **Modular RTP Sequence & Timestamp Wraparound**: `internal/raop/streamer.go`, `internal/airplay2/realtime.go`, and `internal/airplay2/buffered.go` (`FlushBuffered`) use `int16(b-a) > 0` / `int16(seqno-untilSeq) < 0` for 16-bit sequence numbers and `int32(a-b)` for 32-bit RTP timestamps. Preserve modular arithmetic whenever modifying ring indexing, flush, or NACK logic.
5. **1000 ms Volume Echo Suppression**: `internal/bridge/manager.go` tracks `VolumeStampTx` and `VolumeStampRx` per coordinator and drops echoed GENA (`HandleGENANotify`) or AirPlay (`HandleRAOPVolume`) updates within `1000 ms`. Group volumes remain `float64` across `ScaleGroupVolumes` so quiet speakers do not stick at `0`.
6. **Lock Ordering in `raop`, `airplay2`, & `bridge.Manager`**: Never invoke external callbacks (`OnPlay`, `OnEvent`, `httpstream.Write`, `ffmpeg.Reset`, SOAP calls, or `Speaker.Close`) while holding `Device.mu`, `Manager.mu`, or session mutexes. Unlock first or dispatch onto `sonos.ActionQueue`.
7. **`httpstream.Stream` Cursor & Cache**: `internal/httpstream/httpstream.go` copies chunks under `s.mu` into caller buffers before blocking TCP `conn.Write`, so `Write()` never stalls on slow or disconnected HTTP clients.
8. **Configuration Precedence**: `config.Load` (defaults + YAML) → CLI flags (`cmd/airsonos/main.go`) → per-device overrides via `cfg.EffectiveFor(udn)`.
9. **Conventional Commits**: Commits and PR titles follow Conventional Commits (`feat:`, `fix:`, `perf:`, `docs:`, `refactor:`, `test:`, `chore:`, `ci:`, and `!` / `BREAKING CHANGE:`) to drive `release-please` versioning, `CHANGELOG.md`, and GHCR releases.
