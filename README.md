<p align="center">
  <img src="assets/logo.svg" alt="AirSonos" width="160" />
</p>

# AirSonos: Send audio to Sonos S2 players using AirPlay

`airsonos` adds **AirPlay 2 (default)** and **AirPlay 1 (RAOP)** receiver support to **Sonos S2** players, making them appear as AirPlay speakers to iPhone, iPad, and macOS clients.

Built in **pure Go (`CGO_ENABLED=0`)** as a minimal multi-arch Alpine Docker image (`linux/amd64`, `linux/arm64`) with `ffmpeg` bundled for AirPlay 2 AAC-LC buffered decoding. Native Linux and macOS binaries are also supported.

## Motivation

I have several **Sonos S2** speakers that still sound great but lack native AirPlay support. I tried [AirConnect](https://github.com/philippe44/AirConnect), which worked as a proof of concept, but ran into noticeable playback delays and AirPlay 1 limitations that broke compatibility with several of my apps.

Using AirConnect as a blueprint, I built **AirSonos** to add **AirPlay 2** support (with AirPlay 1 kept as a fallback) and reduce startup delay. I chose **Go** because its standard library already provides much of the networking, HTTP, XML, concurrency, and cryptography foundation needed—making the codebase much simpler to write and maintain than pure C.

## Features
- **AirPlay 2 default (`protocol: airplay2`)** with per-device or global fallback to AirPlay 1 (`protocol: airplay1` / `-p airplay1`).
- **Buffered TCP (Type 103)** for Apple Music / Podcasts (AAC-LC via `ffmpeg` and lossless ALAC) and **Realtime UDP (Type 96)** for low-latency third-party / system audio (ALAC and PCM).
- **Zero-setup transient HAP pairing** (`X-Apple-HKP: 4`) and encrypted reverse event channel for play/pause/stop/volume feedback between Sonos S2 and iOS/macOS.
- Discovers Sonos S2 ZonePlayers (`swGen >= 2`) via SSDP and ignores S1 / non-Sonos UPnP devices.
- Advertises standalone players and Sonos group coordinators via mDNS (`_airplay._tcp` + `_raop._tcp`), suppressing grouped slaves cleanly.
- Serves continuous **FLAC** (default) or **WAV** streams over HTTP/1.0 with a 2 MiB circular replay cache (`Range` support).
- Bidirectional volume sync with Sonos `ZoneGroupTopology` scaling and 1000 ms echo suppression.

## Quick Start (Linux with Docker Compose)

`airsonos` is built and published as a multi-arch Alpine image (`ghcr.io/janthoe/airsonos:latest`, `linux/amd64` and `linux/arm64`) designed to run on a **native Linux host** (Ubuntu, Debian, or Raspberry Pi OS) with Docker Engine and Docker Compose v2.

> **Linux host requirement**: `network_mode: host` requires a native Linux host so the container shares the host's real LAN interface for SSDP multicast (`239.255.255.250:1900`), mDNS (`224.0.0.251:5353`), LAN-routable HTTP pull/GENA callbacks, and dynamic AirPlay 2 ports. Docker Desktop on macOS/Windows runs containers inside a Linux VM that does not bridge LAN multicast — on macOS, use the [native binary](#macos-native-binary) instead. An Avahi reflector on a NAT bridge cannot replace host networking; if you prefer not to share the host network namespace on Linux, enable the commented `macvlan` alternative in [docker-compose.yml](docker-compose.yml).

### Deploy with Docker Compose

1. Create a config directory owned by UID/GID `1000` (the non-root `airsonos` user inside the container) and download [docker-compose.yml](docker-compose.yml):
   ```bash
   mkdir -p airsonos/config
   sudo chown 1000:1000 airsonos/config
   cd airsonos
   curl -fsSLO https://raw.githubusercontent.com/janthoe/airsonos/main/docker-compose.yml
   ```

2. *(Optional)* Generate a starter `config.yaml` from discovered Sonos S2 players:
   ```bash
   docker compose run --rm airsonos -i /config/config.yaml
   ```

3. Start the container:
   ```bash
   docker compose up -d
   ```

4. Check container health and logs:
   ```bash
   docker compose ps
   curl -fsS http://127.0.0.1:9490/healthz
   docker compose logs -f
   ```
   `docker compose ps` should report `(healthy)` once the bridge manager finishes initializing.

5. *(Optional)* If `ufw` is enabled on your Linux host, allow LAN discovery and optional Prometheus scraping:
   ```bash
   sudo ufw allow in on eth0 proto udp to any port 5353,1900 comment "airsonos mDNS/SSDP"
   # Optional: only if Prometheus scrapes from another host
   sudo ufw allow in on eth0 proto tcp to any port 9490 comment "airsonos metrics"
   ```
   *(Replace `eth0` with your LAN interface name from `ip route`.)*

### Using `docker run`

```bash
mkdir -p ./config
sudo chown 1000:1000 ./config
docker run -d \
  --name airsonos \
  --restart unless-stopped \
  --network=host \
  -v "$(pwd)/config:/config" \
  --health-cmd="/usr/local/bin/airsonos --healthcheck -x /config/config.yaml" \
  --health-interval=30s \
  --health-timeout=5s \
  --health-start-period=10s \
  --health-retries=3 \
  ghcr.io/janthoe/airsonos:latest
```

## Observability & Health Check

An embedded HTTP server listens on `:9490` by default (configurable via `metrics_addr` or `--metrics-addr`; set to `"off"` to disable). It is skipped during `-i` discovery-only mode.

- **`GET` / `HEAD /healthz`**: Returns `200 OK` JSON `{"status":"ok","coordinators":N,"slaves":M,"disabled":D,"streaming":S}` once the bridge is running, or `503 Service Unavailable` (`{"status":"starting"}`) during startup/restart. Used by the built-in `--healthcheck` command in the `Dockerfile` and `docker-compose.yml` health checks.
- **`GET /metrics`**: Prometheus exposition format exposing:
  - **Process & runtime resource usage**: `process_*` (Linux `/proc` CPU seconds, RSS/VSZ memory, open/max FDs, start time) and `go_*` (goroutines, heap/alloc/GC, threads).
  - **HTTP audio stream server**: `airsonos_http_stream_requests_total{method,status}`, `airsonos_http_stream_active_connections`, `airsonos_http_stream_bytes_written_total`, `airsonos_http_stream_bytes_sent_total`, `airsonos_http_stream_range_requests_total`, `airsonos_http_stream_buffer_overruns_total`.
  - **Sonos HTTP SOAP/GENA**: `airsonos_sonos_soap_requests_total{action,status}`, `airsonos_sonos_soap_duration_seconds{action}` (native histogram), `airsonos_sonos_gena_notifications_total{status}`.
  - **Observability HTTP server**: `airsonos_http_requests_total{handler,method,status}`, `airsonos_http_request_duration_seconds{handler,method}` (native histogram).
  - **Players & build**: `airsonos_players{role="coordinator"|"slave"|"disabled"}`, `airsonos_players_streaming`, `airsonos_build_info{version}`.

Example `prometheus.yml` scrape configuration:

```yaml
scrape_configs:
  - job_name: airsonos
    scrape_interval: 15s
    scrape_native_histograms: true
    static_configs:
      - targets: ["<linux-host-ip>:9490"]
```

## Configuration (`config.yaml`)

Settings under `common:` apply to all players unless overridden per entry under `devices:`:

```yaml
log_level: info
max_players: 32
binding: ""
ports: ""
ffmpeg_path: ""          # optional path to ffmpeg (defaults to "ffmpeg" on PATH)
metrics_addr: ":9490"    # Prometheus /metrics and /healthz HTTP address ("off" to disable)
common:
  enabled: true
  protocol: airplay2     # airplay2 (single-room pacing; no AirPlay 2 multi-room grouping) | airplay1
  icon: speaker          # speaker | homepod | airplay (AirPlay 2 picker icon)
  codec: flac
  latency: "1000:0"      # increase second value (e.g. "1000:500" or "1000:2000") if experiencing underruns
  drift: false
  flush: true
  stream_type: broadcast
  max_volume: 100
  artwork: ""
devices:
  - udn: uuid:RINCON_5CAAFD53117001400
    name: Office+
    mac: bb:bb:0d:d9:13:3a
    enabled: true
    # protocol: airplay1 # optional per-device override
    # icon: homepod      # optional per-device override (speaker | homepod | airplay)
```

### CLI Flags

Pass flags via `command:` in [docker-compose.yml](docker-compose.yml) or on the command line (run with `-h` for defaults):
- `-p <airplay2|airplay1>` — AirPlay protocol (`airplay2` default, `airplay1` fallback)
- `--icon <speaker|homepod|airplay>` — AirPlay 2 picker icon (`speaker` default, `homepod`, or `airplay`)
- `--ffmpeg <path>` — path to `ffmpeg` binary (default: `ffmpeg` on `PATH`)
- `--metrics-addr <addr|off>` — HTTP address for Prometheus `/metrics` and `/healthz` (default `:9490`, `"off"` to disable)
- `--healthcheck` — probe the running `/healthz` endpoint (honoring `metrics_addr` / `-x`) and exit `0` if healthy
- `-b <ip|iface>` — network interface name or IPv4 address to bind
- `-a <port>[:<count>]` — inbound port base and count (default range 128) for RTSP/RTP/event/buffered ports
- `-c <flac[:<level>/<blocksize>]|wav>` — output audio codec (`flac` default, `wav` uncompressed; FLAC blocksize `1152..16384`)
- `-S <broadcast|track>` — how Sonos presents the stream (default `broadcast`)
- `-x <file>` — read configuration from YAML file (default `./config.yaml`)
- `-i <file>` — discover Sonos S2 players, write `<file>`, and exit
- `-I` — auto-save config file on network discovery updates
- `-l <[rtp][:http][:f]>` — RTP and HTTP buffering latency in ms (`:f` forces silence fill)
- `-r` — let NTP timing reference drift without inserting/dropping frames
- `-v <0..100>` — max volume cap
- `-N "<format>"` — AirPlay speaker name format (default `"%s+"`)
- `-d <error|warn|info|debug>` — set log level (also accepts `all=<level>`)
- `-f <file>` — append logs to `<file>`
- `-u <count>` — maximum Sonos S2 players (default `32`)
- `--noflush` — ignore AirPlay `FLUSH` / `FLUSHBUFFERED` commands

## AirPlay 2 Scope & Limitations

- **AirPlay 2 multi-room grouping is not supported**: `airsonos` accepts AirPlay 2 `PTP` and `NTP` setup without requiring root privileges, UDP ports 319/320, or `nqptp`, pacing playback locally for single-room Sonos streaming. Each advertised speaker acts as an independent AirPlay 2 target; Sonos-native speaker groups remain synchronized via Sonos coordinator replication.
- **No tight mixed-vendor sync**: Sonos pulls audio over HTTP/1.0 with an internal UPnP buffer (~1–3s), so playback will not phase-lock alongside HomePods or native AirPlay 2 speakers.
- **Transient HAP pairing only**: Speakers pair dynamically without Apple Home app provisioning or a persistent key database.
- **Text metadata only**: Track title, artist, and album DMAP metadata (`minm`/`asar`/`asal`) are forwarded alongside static configured `artwork`; live album artwork HTTP forwarding is not included.

## Network Ports
- UDP `5353` — mDNS (`_airplay._tcp`, `_raop._tcp`, and `_dacp._tcp` for AirPlay 1)
- UDP `1900` — SSDP multicast (`239.255.255.250:1900`)
- TCP `9490` — Prometheus `/metrics` and `/healthz` HTTP server (configurable via `metrics_addr` / `--metrics-addr`)
- TCP `RTSP`, `Event`, `Buffered Audio`, and `HTTP` stream pull ports (ephemeral, or constrained via `-a`)
- UDP `NTP` timing & realtime `RTP` (`DATA`, `CONTROL`) per active stream (ephemeral, or constrained via `-a`)

## Alternative Installation

### Ubuntu / Linux (`systemd` without Docker)

Install `ffmpeg` (`sudo apt update && sudo apt install -y ffmpeg`), place the Linux binary (`airsonos-linux-amd64` or `airsonos-linux-arm64`) at `/var/lib/airsonos/airsonos`, and install [airsonos.service](airsonos.service):

```ini
[Unit]
Description=AirSonos bridge
After=network-online.target
Wants=network-online.target

[Service]
# Default AirPlay 2 mode requires ffmpeg on PATH (or ffmpeg_path / --ffmpeg).
# Pass -p airplay1 to run in AirPlay 1 mode without ffmpeg.
ExecStart=/var/lib/airsonos/airsonos -l 1000:0 -Z -x /var/lib/airsonos/config.yaml
Restart=on-failure
RestartSec=30

[Install]
WantedBy=multi-user.target
```

### macOS (Native Binary)

Docker Desktop on macOS runs containers inside a Linux VM where LAN multicast (`--network=host`) cannot reliably reach Sonos players or local AirPlay clients. On macOS, install `ffmpeg` via Homebrew and run the native binary directly (download `airsonos-darwin-arm64` from GitHub Releases for Apple Silicon, or [build from source](#building-from-source)):

```bash
brew install ffmpeg
./bin/airsonos -l 1000:0
```

Interactive console commands (when started without `-Z` and with stdin attached):
- `dump` / `dumpall` — print active (or all) Sonos S2 players, coordinator/slave state, RTSP port, and volume
- `save [file]` — save current YAML configuration (defaults to `-x` path)
- `loglevel <error|warn|info|debug>` — adjust log level live
- `exit` / `quit` — graceful shutdown (`AVTransport Stop` + GENA unsubscribe + mDNS withdraw)

For background operation, run `/path/to/bin/airsonos -Z -x /path/to/config.yaml -f /path/to/airsonos.log` in a `LaunchAgent` plist.

### Building from Source

Using the [Makefile](Makefile) (requires Go 1.26+, and `ffmpeg` at runtime for AirPlay 2 mode):

```bash
make build         # Build native bin/airsonos
make build-linux   # Cross-compile Linux arm64 and amd64 binaries
make build-all     # Build native, Linux (amd64/arm64), and macOS (arm64) binaries
make docker-build  # Build local Docker image (airsonos:local)
make test          # Run unit tests with -race
make check         # Run fmt-check, vet, and test
make help          # List all targets
```

### Releasing

Commits and pull request titles on `main` follow [Conventional Commits](https://www.conventionalcommits.org/). Pushing to `main` triggers Release Please to maintain release PRs and `CHANGELOG.md`. On the 1st of each month at `09:00 UTC`, a scheduled run auto-merges and publishes any pending release (including Dependabot `chore(deps):` updates) as long as no other release occurred since the previous scheduled run. When a release is created, multi-arch Docker images (`linux/amd64`, `linux/arm64`) are published to `ghcr.io/janthoe/airsonos` and prebuilt binaries (`airsonos-linux-amd64`, `airsonos-linux-arm64`, `airsonos-darwin-arm64`, plus `checksums.txt`) are attached as GitHub Release assets.

## Documentation

Developer and contributor docs live in [docs/](docs/README.md):

- [Architecture](docs/architecture.md) — package layout, concurrency, lock-ordering invariants, networking, and observability
- [AirPlay 1 (RAOP) Spec](docs/airplay1.md) — mDNS, RTSP/1.0, RSA-OAEP + AES-128-CBC, RTP/NTP UDP, and DACP feedback
- [AirPlay 2 Spec & Notes](docs/airplay2.md) — dual mDNS, HAP pairing, FairPlay SAPv3, Type 103/96 audio, and live macOS/iOS findings (Bit 41 PTP, Bit 26 speaker icon split)
- [Streaming Flow](docs/streaming-flow.md) — end-to-end pipeline, transcoding, 2 MiB HTTP cache, startup latency tuning (~4s → ~1.5s), and echo suppression
- [Sonos S2 Spec](docs/sonos.md) — SSDP discovery, S2 gate, `ZoneGroupTopology`, UPnP SOAP, GENA eventing, and HTTP pull quirks

## License & Maintenance

This project is provided **as-is** under the [MIT License](LICENSE), without warranty or support commitments.

It is published for reference and personal use and is **not accepting pull requests, issues, or feature requests**. If you want changes or additional features, please fork the repository and maintain your own version — [docs/](docs/README.md) is a good starting point.
