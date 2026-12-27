# Lightweight AirPlay 1 (RAOP) Protocol Spec

Specification of the AirPlay 1 (Remote Audio Output Protocol) subset implemented in [`internal/raop`](../internal/raop) and [`internal/mdns`](../internal/mdns). Select it globally with `-p airplay1` / `common.protocol: airplay1` or per device under `devices[].protocol`.

**When to use AirPlay 1**: Zero `ffmpeg` runtime dependency (pure-Go ALAC decode only), lower memory footprint, and simple unencrypted RTSP control. Trade-offs compared to AirPlay 2: no buffered AAC-LC TCP mode, tighter real-time timing requirements, and legacy receiver UX on modern iOS/macOS.

## 1. mDNS Discovery (`_raop._tcp`)

Each standalone Sonos S2 player or group coordinator is advertised on `_raop._tcp.local.` using a per-speaker hostname (`airsonos-<12-hex-mac>.local.`).

- **Instance name**: `<12-HEX-MAC>@<Name>`, truncated to `63` bytes on valid UTF-8 rune boundaries (`mdns.FormatRAOPInstance`).
- **TXT record** (`mdns.RAOPTXT`):

| Key | Value | Meaning |
| --- | --- | --- |
| `am` | `<model>` | Device model string (defaults to `airsonos`). |
| `tp` | `UDP` | RTP audio transport. |
| `sm` | `false` | Secure mode disabled. |
| `sv` | `false` | Password/auth verification disabled. |
| `ek` | `1` | Encryption key scheme (RSA-encrypted AES-128). |
| `et` | `0,1` | Encryption types: none (`0`), RSA (`1`). |
| `md` | `0,1,2` | Metadata types: text (`0`), artwork (`1`), progress (`2`). |
| `cn` | `0,1` | Codecs: PCM (`0`), ALAC (`1`). |
| `ch` | `2` | Stereo channels. |
| `ss` | `16` | 16-bit samples. |
| `sr` | `44100` | 44.1 kHz sample rate. |
| `vn` | `3` | Protocol version. |
| `txtvers` | `1` | TXT record version. |

## 2. RTSP/1.0 Control Session (TCP)

`raop.Server` listens on a TCP port (ephemeral or constrained by `-a <base>:<count>`) with a `30s` idle timeout.

```mermaid
sequenceDiagram
  participant C as AirPlay 1 Sender
  participant S as raop.Server
  participant St as raop.streamer

  C->>S: OPTIONS (optional Apple-Challenge)
  S-->>C: 200 OK (Public + Apple-Response RSA sig)
  C->>S: ANNOUNCE (SDP: a=rsaaeskey, a=aesiv, a=fmtp)
  S-->>C: 200 OK
  C->>S: SETUP (Transport: control_port, timing_port)
  S->>St: Bind UDP audio/ctrl/timing + HTTP stream
  S-->>C: 200 OK (server_port, control_port, timing_port, Session)
  C->>S: RECORD (RTP-Info: seq, rtptime)
  S-->>C: 200 OK
  C->>S: SET_PARAMETER (volume dB / DMAP metadata)
  S-->>C: 200 OK
  C->>S: FLUSH (RTP-Info: seq, rtptime)
  S-->>C: 200 OK
  C->>S: TEARDOWN
  S-->>C: 200 OK
```

- **`ANNOUNCE`**: Parses SDP lines:
  - `a=rsaaeskey:<b64>` — RSA-encrypted 16-byte AES-128 session key.
  - `a=aesiv:<b64>` — 16-byte AES-CBC initialization vector.
  - `a=fmtp:<12 ints>` — ALAC decoder parameters (frame size, bit depth, sample rate, etc.).
- **`SETUP`**: Extracts sender `control_port` and `timing_port` from `Transport:`, saves optional `DACP-ID` and `Active-Remote` headers, and creates a `StreamSession` binding three UDP sockets + an `httpstream.Stream`.
- **`SET_PARAMETER`**:
  - `text/parameters` (`volume: <dB>`): maps AirPlay dB (`-30..0`, muted at `-144`) to normalized `[0..1]`.
  - `application/x-dmap-tagged`: parsed by `internal/dmap` for `minm` (title), `asar` (artist), and `asal` (album).
- **`FLUSH`**: Resets ring buffer and HTTP replay cache unless `--noflush` is configured or the flush is silence-only (pause).
- **`TEARDOWN`**: Closes the UDP sockets and HTTP stream and emits `EventStop`.

## 3. Cryptography (`internal/raop/crypto.go`)

- **`Apple-Challenge` / `Apple-Response`**: Signed with the embedded AirPort Express RSA-2048 private key using `PKCS1v15`.
- **Key unwrap (`DecryptAESKey`)**: Decrypts `rsaaeskey` via **RSA-OAEP-SHA1**.
- **Audio packets (`DecryptAudioPacket`)**: Decrypts RTP audio payloads using **AES-128-CBC** over complete 16-byte blocks with the session `aesiv` reset for every packet. Any trailing `<16` bytes are left unencrypted per the RAOP spec.

## 4. UDP Audio, Control, and Timing (`internal/raop/streamer.go`)

| Socket | Packet Type (`pkt[1] & 0x7f`) | Direction | Purpose |
| --- | --- | --- | --- |
| Audio (`server_port`) | `0x60` | Sender → AirSonos | Primary RTP audio packet (12B RTP header + encrypted ALAC/PCM). |
| Control (`control_port`) | `0x54` | Sender → AirSonos | RTP/NTP sync packet mapping RTP timestamp to sender NTP clock. |
| Control (`control_port`) | `0x55` | AirSonos → Sender | Resend request (NACK) for missing sequence numbers. |
| Control (`control_port`) | `0x56` | Sender → AirSonos | Retransmitted RTP audio packet (+4B header before inner RTP packet). |
| Timing (`timing_port`) | `0x52` / `0x53` | Bidirectional | NTP-like clock request/response for sender/receiver offset tracking. |

### Ring Buffer & Modular Arithmetic

- Fixed `2048`-frame circular buffer (`bufferFrames = 2048`) indexed by `seqno % 2048`.
- **All sequence and timestamp comparisons use modular signed deltas** (`int16(b-a) > 0` for 16-bit sequence numbers, `int32(a-b)` for 32-bit RTP timestamps) so wraparound at `65535` / `2^32` never breaks ordering, flushing, or NACK requests.
- Missing packets trigger `0x55` resend requests with a `150ms` timeout (`resendTimeoutMs`).
- **Drift compensation**: By default, `streamer` tracks sender/receiver clock drift and inserts or drops frames when drift crosses `gapThresholdMs = 8ms` for `gapCountLimit = 20` consecutive intervals. Pass `-r` (`common.drift: true`) to disable insert/drop.

## 5. DACP Remote Feedback (`internal/raop/dacp.go`)

When Sonos state or volume changes locally, `bridge.Manager` forwards feedback to the AirPlay 1 sender:

1. Resolves `_dacp._tcp.local.` matching the `DACP-ID` captured during `SETUP`.
2. Sends `HTTP/1.0 GET /ctrl-int/1/<cmd>` with header `Active-Remote: <value>` (`2s` timeout):
   - `play`, `pause`, `stop`
   - `setproperty?dmcp.device-volume=<dB>` (with `dB = (norm - 1.0) * 30.0`, or `-144.0` when `norm == 0`).

## 6. Known Limitations

- AirPlay 1 supports a single sender session per virtual speaker.
- Legacy AirPlay 1 audio has no buffered AAC-LC mode and cannot participate in Apple Music lossless/AirPlay 2 multi-room flows.
- No live album artwork forwarding (text DMAP metadata plus static configured `artwork` only).
