<p align="center">
  <img src="assets/logo.svg" alt="AirSonos" width="160" />
</p>

# AirSonos: Send audio to Sonos S2 players using AirPlay

`airsonos` adds **AirPlay 2 (default)** and **AirPlay 1 (RAOP)** receiver support to **Sonos S2** players, making them appear as AirPlay speakers to iPhone, iPad, and macOS clients.

Built in **pure Go (`CGO_ENABLED=0`)** as a minimal multi-arch Alpine Docker image (`linux/amd64`, `linux/arm64`) with `ffmpeg` bundled for AirPlay 2 AAC-LC buffered decoding. Native Linux and macOS binaries are also supported.

*Inspired by [AirConnect](https://github.com/philippe44/AirConnect).*

## Features
- **AirPlay 2 default (`protocol: airplay2`)** with per-device or global fallback to AirPlay 1 (`protocol: airplay1` / `-p airplay1`).
- **Buffered TCP (Type 103)** for Apple Music / Podcasts (AAC-LC via `ffmpeg` and lossless ALAC) and **Realtime UDP (Type 96)** for low-latency third-party / system audio (ALAC and PCM).
- **Zero-setup transient HAP pairing** (`X-Apple-HKP: 4`) and encrypted reverse event channel for play/pause/stop/volume feedback between Sonos S2 and iOS/macOS.
- Discovers Sonos S2 ZonePlayers (`swGen >= 2`) via SSDP and ignores S1 / non-Sonos UPnP devices.
- Advertises standalone players and Sonos group coordinators via mDNS (`_airplay._tcp` + `_raop._tcp`), suppressing grouped slaves cleanly.
- Serves continuous **FLAC** (default) or **WAV** streams over HTTP/1.0 with a 2 MiB circular replay cache (`Range` support).
- Bidirectional volume sync with Sonos `ZoneGroupTopology` scaling and 1000 ms echo suppression.

## Quick Start (Ubuntu / Linux with Docker)

The recommended deployment runs the published multi-arch image (`ghcr.io/janthoe/airsonos:latest`) on a Linux host (e.g., Ubuntu) with Docker and Docker Compose. Images are published to GitHub Container Registry on every release.

### Using Docker Compose (Recommended)

1. Create a directory for your config and download [docker-compose.yml](docker-compose.yml):
   ```bash
   mkdir -p airsonos/config
   cd airsonos
   curl -fsSLO https://raw.githubusercontent.com/janthoe/airsonos/main/docker-compose.yml
   ```
   *(If you run a custom config, place it at `./config/config.yaml`. The container runs as UID/GID `1000`, so ensure `./config` is writable by `1000:1000` if using `-I` auto-save or `-i` discovery.)*

2. Start `airsonos`:
   ```bash
   docker compose up -d
   ```

3. View logs or follow discovery:
   ```bash
   docker compose logs -f
   ```

4. Optionally generate a starter `config.yaml` with discovered Sonos S2 players:
   ```bash
   docker compose run --rm airsonos -i /config/config.yaml
   docker compose restart
   ```

### Using `docker run`

```bash
mkdir -p ./config
docker run -d \
  --name airsonos \
  --restart unless-stopped \
  --network=host \
  -v "$(pwd)/config:/config" \
  ghcr.io/janthoe/airsonos:latest
```

> **Networking note**: `network_mode: host` is required on Linux because `airsonos` uses embedded pure-Go mDNS (`brutella/dnssd` on UDP `5353`), SSDP multicast (`239.255.255.250:1900`), LAN-routable HTTP pull and GENA callback URLs, and dynamic AirPlay ports. An Avahi reflector on a NAT bridge cannot replace host networking. If you prefer not to share the host network namespace, enable the commented `macvlan` example in [docker-compose.yml](docker-compose.yml) to give the container its own L2 LAN IP.

## Configuration (`config.yaml`)

Settings under `common:` apply to all players unless overridden per entry under `devices:`:

```yaml
log_level: info
max_players: 32
binding: ""
ports: ""
ffmpeg_path: ""          # optional path to ffmpeg (defaults to "ffmpeg" on PATH)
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

Docker Desktop on macOS runs containers inside a Linux VM where LAN multicast (`--network=host`) cannot reliably reach Sonos players or local AirPlay clients. On macOS, install `ffmpeg` via Homebrew and run the native binary directly:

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
make docker-build  # Build local Docker image (airsonos:local)
make test          # Run unit tests with -race
make check         # Run fmt-check, vet, and test
make help          # List all targets
```

### Releasing

Commits and pull request titles on `main` follow [Conventional Commits](https://www.conventionalcommits.org/). Pushing to `main` triggers Release Please to maintain release PRs and `CHANGELOG.md`, and multi-arch Docker images (`linux/amd64`, `linux/arm64`) are published to `ghcr.io/janthoe/airsonos` only when a release is created.
