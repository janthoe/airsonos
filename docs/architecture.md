# Application Architecture

AirSonos is a single-binary pure-Go bridge (`CGO_ENABLED=0`) that discovers **Sonos S2** players on the local LAN and exposes each standalone player or group coordinator as an **AirPlay 2** (default) or **AirPlay 1 (RAOP)** receiver.

## System Overview

```mermaid
flowchart TD
  Client["AirPlay 2 / 1 Client (iOS, iPadOS, macOS)"]
  MDNS["internal/mdns (brutella/dnssd)"]
  AP2["internal/airplay2 + hap (RTSP/HAP/FP/Audio/Event)"]
  AP1["internal/raop (RTSP/RTP/DACP)"]
  Codec["internal/codec (alac, ffmpeg, flac, wav)"]
  HTTP["internal/httpstream (HTTP/1.0 + 2 MiB Cache)"]
  Bridge["internal/bridge (Manager + Speaker Adapters)"]
  SonosPkg["internal/sonos (SSDP, SOAP, Topology, GENA)"]
  Telemetry["internal/telemetry (/healthz + /metrics)"]
  Sonos["Sonos S2 Player (LAN)"]
  Prom["Prometheus Scraper"]

  Client <-->|"mDNS _airplay._tcp / _raop._tcp"| MDNS
  Client <-->|"AP2 HAP + RTSP + Type 103/96"| AP2
  Client <-->|"AP1 RTSP + RTP/UDP + DACP"| AP1
  AP2 --> Codec
  AP1 --> Codec
  Codec --> HTTP
  AP2 -->|"Events"| Bridge
  AP1 -->|"Events"| Bridge
  MDNS --- Bridge
  Bridge --> SonosPkg
  SonosPkg <-->|"SSDP / SOAP / GENA"| Sonos
  Sonos -->|"HTTP GET /stream-N.flac"| HTTP
  Bridge -->|"Stats()"| Telemetry
  HTTP -->|"Stream Counters"| Telemetry
  SonosPkg -->|"SOAP / GENA Metrics"| Telemetry
  Prom -->|"GET /metrics :9490"| Telemetry
```

## Package Layout

| Package | Responsibility |
| --- | --- |
| [`cmd/airsonos`](../cmd/airsonos) | CLI flag parsing, YAML config loading, fail-fast `ffmpeg` check (when AirPlay 2 is enabled), `--healthcheck` probe, `--discover` (`-i`) mode, interactive console, signal handling, and IP-change restart loop. |
| [`internal/config`](../internal/config) | YAML schema (`config.yaml` with `KnownFields(true)`), atomic file saves, protocol/icon/latency/port-range/metrics-addr validation, deterministic `0xbb:0xbb` MAC derivation, and `EffectiveFor(udn)` merging. |
| [`internal/mdns`](../internal/mdns) | Single shared `brutella/dnssd` responder advertising `_airplay._tcp` + `_raop._tcp` (AirPlay 2) or `_raop._tcp` (AirPlay 1), `_dacp._tcp` lookup, UTF-8-safe 63-byte truncation, per-speaker `.local.` hostnames, icon-to-identity mapping, and deterministic Ed25519/UUID derivation. |
| [`internal/airplay2`](../internal/airplay2) | Concurrent per-connection RTSP/HTTP server, `/info` plist builder, FairPlay SAPv3 `/fp-setup` responder, optional UDP NTP responder, ChaCha20-Poly1305 audio decryptor, Type 103 buffered TCP receiver, Type 96 realtime UDP receiver, and encrypted reverse event channel. |
| [`internal/airplay2/hap`](../internal/airplay2/hap) | Transient HAP pairing (3072-bit SRP-6a RFC 5054, `pair-verify` M2 auth-error probe, HKDF-SHA512 directional key derivation, `EncryptedConn` ChaCha20-Poly1305 framing). |
| [`internal/raop`](../internal/raop) | Preserved AirPlay 1 fallback: RTSP/1.0 server, Apple RSA-OAEP-SHA1 + AES-128-CBC audio crypto, UDP RTP/control/timing ring-buffer streamer, and DACP remote control client. |
| [`internal/codec`](../internal/codec) | `StreamEncoder` interface and codec spec parser (`flac`, `wav`), plus sub-packages: `alac` (pure-Go 16-bit decoder), `ffmpeg` (external CLI pipe AAC-LC decoder), `flac` (streaming encoder with CONSTANT/FIXED 0–4, mid-side stereo, CRC-8/16), and `wav` (streaming 44-byte RIFF/WAVE encoder). |
| [`internal/dmap`](../internal/dmap) | Recursive DMAP metadata parser extracting `minm` (title), `asar` (artist), and `asal` (album). |
| [`internal/httpstream`](../internal/httpstream) | Shared HTTP/1.0 server backed by a 2 MiB circular replay cache supporting `HEAD`, `GET`, and `Range: bytes=N-` (`206 Partial Content`). |
| [`internal/sonos`](../internal/sonos) | SSDP active search + passive multicast listener, S2 XML description gate (`swGen >= 2`), `ZoneGroupTopology` parser and `float64` group volume scaler, UPnP SOAP 1.1 client with XML-escaped DIDL-Lite builder, serialized `ActionQueue`, and GENA HTTP callback server. |
| [`internal/bridge`](../internal/bridge) | Central `Manager` coordinating discovery, topology transitions (coordinator vs slave), GENA subscriptions, 500 ms state polling, 1000 ms volume echo suppression, and dual-stack speaker adapters (`liveSpeakerFactory`). |
| [`internal/telemetry`](../internal/telemetry) | Dedicated-registry Prometheus HTTP server (`:9490` default) exposing `/healthz`, `/metrics` (native histograms for timing, process/Go resource collectors, HTTP stream, SOAP/GENA, player gauges), and lock-free shared metric helpers. |

## Concurrency & Lifecycle

At runtime, the following long-lived loops operate concurrently:

1. **SSDP discovery loop** (every `30s`) plus a passive multicast listener reacting to `ssdp:alive`, `ssdp:byebye`, and group updates.
2. **Topology sync loop** (every `30s`) calling `GetZoneGroupState` to promote standalone/coordinator players and suppress grouped slaves.
3. **Host IP watch loop** (every `30s`) triggering a clean restart (`restartCh` in `cmd/airsonos/main.go`) if the bound interface's IPv4 changes. The telemetry HTTP server stays up across restarts and reports `503 {"status":"starting"}` while rebinding.
4. **Per-device poll loop** (every `500ms`) querying `GetTransportInfo` / `GetPositionInfo` and renewing GENA subscriptions at `timeout / 2` (`60s` for the default `120s` subscription).
5. **Per-device `sonos.ActionQueue`** executing outbound UPnP SOAP calls sequentially in FIFO order per player so `SetAVTransportURI` → `Play` → `Stop` → `SetVolume` never race on a Sonos speaker.
6. **AirPlay 2 per-connection goroutines**: `airplay2.Server` spawns one goroutine per accepted TCP socket so concurrent `/info` probes never disrupt an active audio session.
7. **FFmpeg subprocess lifecycle (`internal/codec/ffmpeg.AACDecoder`)**: spawns `ffmpeg` in its own process group (`Setpgid: true`), drains `stdout` on a dedicated goroutine to prevent pipe deadlocks, caps retained `stderr` at `4 KiB`, and tears down child trees cleanly via stdin close → `WaitDelay` (`250ms`) → `syscall.Kill(-pid, SIGKILL)` + `pipeWG.Wait()` + `cmd.Wait()`. (Process-group kill is required on Linux where `/bin/sh` is `dash` and killing only the shell PID leaves grandchild processes holding pipes open.)
8. **Graceful shutdown**: on `SIGINT` / `SIGTERM` (or console `exit`), `Manager.Stop()` withdraws mDNS records, sends `AVTransport Stop` where playing, unsubscribes GENA SIDs, closes AirPlay servers and queues, and finally shuts down the telemetry server with a `3s` timeout.

## Threading & Lock-Ordering Invariants

Keep these rules intact when modifying `bridge`, `airplay2`, `raop`, or `httpstream`:

1. **No nested manager → device locks**: `Manager.mu` must never be held while acquiring `Device.mu`. Methods like `Manager.Stats()` and `Manager.DumpDevices()` copy the `*Device` slice under `m.mu`, unlock `m.mu`, then lock each `d.mu` briefly in turn.
2. **No callbacks or I/O under mutexes**: Never invoke `OnPlay`, `OnEvent`, `httpstream.Write`, `ffmpeg.Reset`, SOAP calls, or `Speaker.Close` while holding `Device.mu`, `Manager.mu`, or session mutexes. Release the lock first or dispatch onto `sonos.ActionQueue`.
3. **Session preemption outside `Server.mu`**: In `internal/airplay2/server.go`, `SETUP` swaps `s.activeSession` under `s.mu` and closes the replaced session only after unlocking `s.mu`.
4. **Non-blocking `httpstream.Write`**: `httpstream.Stream.readChunk` copies bytes into caller-owned buffers under `s.mu` and releases `s.mu` before calling TCP `conn.Write`, so slow or disconnected Sonos clients never stall audio producers.
5. **Lock-free telemetry**: Metric updates inside `httpstream`, `sonos`, and `telemetry` use Prometheus atomic counters/histograms and never take application locks.

## Configuration Precedence

Configuration resolves in four layers (later layers override earlier ones):

```text
config.Default()
  → YAML file loaded via config.Load()   (dec.KnownFields(true) rejects typos)
    → CLI flags in cmd/airsonos/main.go  (-p, --icon, --ffmpeg, --metrics-addr, -b, -a, -c, -l, ...)
      → Per-device overrides             (cfg.EffectiveFor(udn) under devices[])
```

## Networking & Deployment

- **Why Linux `network_mode: host` (or `macvlan`) is required**:
  - `airsonos` embeds pure-Go mDNS (`brutella/dnssd`, UDP `5353`) rather than talking to `avahi-daemon` over D-Bus, so an Avahi reflector on a NAT bridge cannot replace host networking.
  - SSDP multicast (`239.255.255.250:1900`) must reach Sonos speakers directly on L2.
  - Bound LAN IPv4 addresses and ephemeral/ranged ports are embedded inside UPnP `SetAVTransportURI`, GENA `CALLBACK`, and AirPlay 2 `SETUP` payloads.
- **Why Docker Desktop on macOS cannot discover Sonos**: On macOS, `network_mode: host` shares the Linux VM's private subnet (e.g., `192.168.65.x`), not `en0`. Multicast stays trapped in the VM and Sonos cannot reach back to pull HTTP audio. Use the native macOS binary (`airsonos-darwin-arm64` or `make build`) instead.
- **Firewall ports on Linux (`ufw`)**: UDP `5353` (mDNS), UDP `1900` (SSDP), TCP/UDP AirPlay & HTTP pull ports (ephemeral or constrained with `-a <base>:<count>`), and optional TCP `9490` for remote Prometheus scraping.

## Observability & Health Check

- Default bind address: `:9490` (configurable via `metrics_addr` or `--metrics-addr`; set to `"off"` / `"disabled"` / `"none"` / `"false"` to disable). Skipped during `-i` discovery-only mode.
- Per-server `prometheus.NewRegistry()` avoids global registry collisions during parallel tests.
- **`GET` / `HEAD /healthz`**: Returns `200 OK` JSON `{"status":"ok","coordinators":N,"slaves":M,"disabled":D,"streaming":S}` once the bridge `Manager` is live, or `503 Service Unavailable` (`{"status":"starting"}`) during startup/restart.
- **`--healthcheck`**: Built-in probe flag used by `Dockerfile` and `docker-compose.yml` (`CMD ["/usr/local/bin/airsonos", "--healthcheck", "-x", "/config/config.yaml"]`), eliminating any dependency on `wget` or `curl`. Reads `metrics_addr` from config, maps wildcard hosts (`""`, `0.0.0.0`, `::`) to `127.0.0.1`, hits `/healthz` with a `3s` timeout, and exits `0` only on HTTP `200`.
- **`GET /metrics`**: Exposes:
  - Resource usage: `process_*` (Linux `/proc` CPU, RSS/VSZ, open/max FDs, start time), `go_*` (goroutines, heap/alloc/GC, threads), `airsonos_build_info{version}`.
  - HTTP audio stream: `airsonos_http_stream_requests_total{method,status}`, `airsonos_http_stream_active_connections`, `airsonos_http_stream_bytes_written_total`, `airsonos_http_stream_bytes_sent_total`, `airsonos_http_stream_range_requests_total`, `airsonos_http_stream_buffer_overruns_total`.
  - Sonos HTTP SOAP/GENA: `airsonos_sonos_soap_requests_total{action,status}`, `airsonos_sonos_soap_duration_seconds{action}` (native histogram), `airsonos_sonos_gena_notifications_total{status}`.
  - Observability server: `airsonos_http_requests_total{handler,method,status}`, `airsonos_http_request_duration_seconds{handler,method}` (native histogram).
  - Players: `airsonos_players{role="coordinator"|"slave"|"disabled"}`, `airsonos_players_streaming`.
- Native histograms use sparse exponential buckets (`NativeHistogramBucketFactor = 1.1`, `NativeHistogramMaxBucketNumber = 100`, `NativeHistogramMinResetDuration = 1h`) with no classic `_bucket` series. Set `scrape_native_histograms: true` in Prometheus.
