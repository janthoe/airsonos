# Lightweight AirPlay 2 Protocol Spec & Experimental Notes

Specification of the AirPlay 2 subset implemented in [`internal/airplay2`](../internal/airplay2), [`internal/airplay2/hap`](../internal/airplay2/hap), and [`internal/mdns`](../internal/mdns), including key findings from live macOS/iOS testing. AirPlay 2 is the default protocol (`protocol: airplay2`).

> **Scope**: AirSonos implements single-room AirPlay 2 playback with local pacing (no `nqptp`, no root privileges, no UDP `319`/`320`). AirPlay 2 multi-room grouping is **not** supported; Sonos-native speaker groups stay synchronized through Sonos coordinator replication.

## 1. Dual mDNS Discovery

For each standalone Sonos S2 player or group coordinator, AirSonos registers **both** `_airplay._tcp` and `_raop._tcp` atomically on the same TCP port (`mdns.Publisher.RegisterAirPlay2`).

- **Per-speaker hostname**: `airsonos-<12-hex-mac>.local.` (`mdns.FormatAirPlayHost`).
- **Deterministic identity (`internal/mdns/identity.go`)**:
  - Ed25519 keypair derived from `SHA-256("airsonos-ap2-ed25519:" + udn)`.
  - UUID (`pi`, `gid`, `psi`) derived from `SHA-256("airsonos-ap2-uuid:" + udn)` formatted with RFC 4122 version 5 (`0x50`) and variant (`0x80`) bits.
- **`_airplay._tcp` TXT record** (`mdns.AirPlay2TXT`):

| Key | Example / Default | Purpose |
| --- | --- | --- |
| `acl` | `0` | Access control level (open). |
| `deviceid` | `bb:bb:0d:d9:13:3a` | Virtual AirPlay MAC (`0xbb:0xbb:...`). |
| `features` | `0x445E4A00,0x1C340` | 64-bit capability bitmask (`0xLOW,0xHIGH`). |
| `fex` | Unpadded base64 LE | 8-byte little-endian `features` encoded with `base64.RawStdEncoding`. |
| `flags` | `0x4` | Status flags (audio cable attached / active receiver). |
| `gcgl` | `0` | Group contains group leader flag. |
| `gid` | `<uuid>` | Group UUID (set to device UUID). |
| `igl` | `0` | Is group leader flag. |
| `model` | `<Sonos model>` or `AudioAccessory5,1` | Hardware model (overridden to `AudioAccessory5,1` for `icon: homepod`). |
| `pi` / `psi` | `<uuid>` | Pairing/system identifier. |
| `pk` | 64 lowercase hex chars | 32-byte Ed25519 public key. |
| `protovers` | `1.1` | AirPlay 2 protocol version. |
| `srcvers` | `366.0` | Receiver source version. |
| `vv` | `1` | AirPlay pairing version. |

The companion `_raop._tcp` record advertises `<12-HEX-MAC>@<Name>` (UTF-8 truncated to `63` bytes) with matching `ft`, `pk`, `sf=0x4`, `et=0,1`, `cn=0,1`, `vs=366.0`, `vn=65537`, `vv=1`.

## 2. Feature Bitmask

`DefaultAirPlay2Features` is `0x0001C340445E4A00` (`0x445E4A00,0x1C340`):

| Bit | Constant | State (default) | Meaning |
| --- | --- | --- | --- |
| 9 | `FeatureAudio` | ON | Audio streaming supported. |
| 11 | `FeatureAudioRedundant` | ON | Redundant audio packets supported. |
| 14 | `FeatureFairPlayAuth4` | ON | FairPlay SAPv3 authentication (`/fp-setup`). |
| 17 | `FeatureAudioMetaDataText` | ON | Text DMAP metadata (`minm`, `asar`, `asal`). |
| 18 | `FeatureAudioFormatPCM` | ON | PCM audio format. |
| 19 | `FeatureAudioFormatALAC` | ON | ALAC audio format (required for AP2). |
| 20 | `FeatureAudioFormatAAC` | ON | AAC audio format (required for AP2). |
| 22 | `FeatureAudioFormatAACELD` | ON | AAC-ELD audio format. |
| 23 | `FeatureAuthRSA` | OFF | Legacy AirPlay 1 RSA auth disabled. |
| 26 | `FeatureAudioAES128MFiSAPv1` | ON for `icon: speaker` | Classifies device as third-party Hi-Fi speaker in macOS/iOS picker (see [Experimental Notes](#6-experimental-notes--gotchas)). |
| 30 | `FeatureUnifiedAdvertisingInfo` | ON | Unified `_airplay._tcp` + `_raop._tcp` advertising. |
| 38 | `FeatureCoreUtilsPairingAndEncryption` | ON | HAP pairing & ChaCha20-Poly1305 control encryption. |
| 40 | `FeatureBufferedAudio` | ON | Type 103 buffered TCP audio. |
| 41 | `FeaturePTP` | ON | Advertised for WHA/`shk` negotiation (paced locally without `nqptp`). |
| 43 | `FeatureSupportsSystemPairing` | OFF | Not using persistent Apple Home system pairing. |
| 46 | `FeatureSupportsHKPairingAndAccessControl` | ON | HAP pairing capability. |
| 47 | `FeatureSupportsHKPeerManagement` | ON | Peer list / `SETPEERS` support. |
| 48 | `FeatureSupportsTransientPairing` | ON | Zero-setup transient pairing (`X-Apple-HKP: 4`). |

## 3. Pairing, Encryption & FairPlay

### 3.1 Transient HAP Pairing (`internal/airplay2/hap`)

1. **Unpaired `POST /pair-verify` probes** (`X-Apple-HKP: 6` or `3`): AirSonos has no persistent pairing store, so it replies `200 OK` with TLV8 `M2` containing `TagState=0x02` and `TagError=0x02` (`ErrorAuthentication`), prompting the sender to switch to transient pairing.
2. **Transient `POST /pair-setup` (`X-Apple-HKP: 4`, `FlagTransient = 0x10`)**: Runs 3072-bit SRP-6a (RFC 5054) across `M1`–`M4`, producing a `64`-byte shared secret `K`.
3. **Directional key derivation (`hap/conn.go`)**: HKDF-SHA512 derives separate 32-byte server read/write keys:
   - Control channel: salt `"Control-Salt"`, info `"Control-Write-Encryption-Key"` (server read) / `"Control-Read-Encryption-Key"` (server write).
   - Event channel: salt `"Events-Salt"`, info `"Events-Write-Encryption-Key"` (server read) / `"Events-Read-Encryption-Key"` (server write).
4. **Encrypted RTSP framing (`hap.EncryptedConn`)**:
   - Each frame is `[2B LE plaintext_len][ciphertext (1..1024B)][16B Poly1305 tag]`.
   - AAD is the 2-byte length prefix.
   - 12-byte nonce is `[0x00,0x00,0x00,0x00][8B LE frame_counter]`, incremented independently per direction starting at `0`.

### 3.2 Pure-Go FairPlay SAPv3 (`internal/airplay2/fairplay.go`)

After the control channel upgrades to ChaCha20-Poly1305, macOS/iOS sends two `POST /fp-setup` requests:

- **Stage 1** (`len=16`, `body[4]==3`): replies with the `142`-byte static SAPv3 message selected by `body[14]`.
- **Stage 2** (`len=164`, `body[4]==3`): replies with the `12`-byte header (`FPLY\x03\x01\x04\x00\x00\x00\x00\x14`) followed by `body[144:164]` (`32` bytes total).

Because AirPlay 2 delivers the stream's 32-byte ChaCha20-Poly1305 key (`shk`) directly inside the HAP-encrypted `SETUP Phase 2` binary plist, no FairPlay key decryption is needed.

## 4. RTSP / Binary Plist Control Sequence

```mermaid
sequenceDiagram
  participant C as AirPlay 2 Sender
  participant S as airplay2.Server
  participant E as EventServer
  participant A as AudioSession (103 / 96)

  C->>S: GET /info (encrypted=false, Bit 26 OFF)
  S-->>C: 200 OK (binary plist + txtAirPlay)
  C->>S: POST /pair-verify (HKP 6 / 3)
  S-->>C: 200 OK (TLV8 M2 ErrorAuthentication)
  C->>S: POST /pair-setup M1..M4 (HKP 4, transient)
  S-->>C: 200 OK (upgrade TCP to ChaCha20-Poly1305)
  C->>S: POST /fp-setup Stage 1 (16B) & Stage 2 (164B)
  S-->>C: 200 OK (142B / 32B)
  C->>S: SETUP Phase 1 (timingProtocol: PTP/NTP/None)
  S->>E: Bind encrypted reverse EventServer
  S-->>C: 200 OK (eventPort, timingPort)
  C->>S: GET /info (encrypted=true, Bit 26 ON for speaker icon)
  S-->>C: 200 OK (binary plist)
  C->>S: GET_PARAMETER / RECORD / SETPEERS / POST /command
  S-->>C: 200 OK
  C->>S: SETUP Phase 2 (stream type 103 or 96, 32B shk)
  S->>A: Bind dataPort (+ ctrlPort for 96) & HTTP stream
  S-->>C: 200 OK (dataPort, controlPort, audioBufferSize)
  C->>S: SET_PARAMETER (volume / DMAP) & FLUSH / FLUSHBUFFERED
  S-->>C: 200 OK
  C->>S: POST /feedback (keepalive every ~2s)
  S-->>C: 200 OK (empty plist)
  C->>S: TEARDOWN (stream-only or full)
  S-->>C: 200 OK
```

- **Concurrent connections**: `airplay2.Server` spawns one goroutine per TCP connection so pre-flight `/info` probes from other Apple devices never disturb an active stream.
- **Session preemption**: A new `SETUP Phase 1` replaces `s.activeSession` under `s.mu` and closes the old session **outside** `s.mu`.
- **Stream-only vs full `TEARDOWN`**: If the binary plist contains `streams: [...]`, only matching audio stream types are stopped (`EventFlush`). An empty/full `TEARDOWN` closes audio, event, and timing sessions and emits `EventStop`.
- **Reverse event channel (`internal/airplay2/event.go`)**: Sender opens TCP to `eventPort` using `Events-*` ChaCha20-Poly1305 keys. Outbound queue capacity is `16`; commands are dropped immediately when `closed || activeConn == nil` so disconnected senders never stall bridge callbacks or leak stale commands into the next session.

## 5. Audio Crypto & Stream Receivers

### Audio Payload Decryption (`internal/airplay2/audio_crypto.go`)

Both Type 103 and Type 96 decrypt payloads with **ChaCha20-Poly1305** using the 32-byte `shk` from `SETUP Phase 2`:

- Wire trailer format: `[ciphertext][16B Poly1305 tag][8B nonce8]` (`AudioTrailerSize = 24`).
- 12-byte nonce: `[0x00,0x00,0x00,0x00][nonce8]`.
- AAD: bytes `4..12` of the 12-byte RTP header (`rtptime || ssrc`).

### Type 103 — Buffered TCP (`internal/airplay2/buffered.go`)

Used by buffered apps (e.g., Apple Music, Podcasts) for AAC-LC (`ct=3`/`4`), ALAC (`ct=2`), or PCM (`ct=1`).

- TCP framing: `[2B BE blockLen][12B RTP header][encrypted audio]`, where `payloadLen = blockLen - 2`.
- Bounded `512`-packet jitter queue (`maxBufferedPackets = 512`).
- Paced locally at `44.1 kHz` with an initial `1500ms` burst (`initialBufferedBurst`) to fill Sonos's HTTP prebuffer quickly.
- `FLUSHBUFFERED` cancels pending frames matching modular `int16(seqno - untilSeq) < 0`, increments `streamGen` on non-silence flush, resets the `ffmpeg` decoder and encoder, and resets the HTTP cache.

### Type 96 — Realtime UDP (`internal/airplay2/realtime.go`)

Used by macOS system audio and low-latency third-party apps for ALAC (`ct=2`) or PCM (`ct=1`).

- UDP packets: `0x60` primary audio (`12B` header), `0x56` retransmitted audio (`+4B` outer header, `16B` total), and `0x55` outgoing NACK (`150ms` timeout).
- `2048`-frame ring buffer (`rtBufferFrames = 2048`) with modular 16-bit sequence indexing.
- Wakes immediately on `onFirstHTTPGET` and newly decoded frames via `wakeCh`.

## 6. Experimental Notes & Gotchas

Findings from live debugging against macOS (`AirPlay/950.7.1`) and Sonos S2 players:

1. **Bit 41 (`FeaturePTP`) + `gid`/`igl`/`gcgl` are required for `shk` delivery**:
   - With Bit 41 OFF, macOS/iOS falls back to legacy behaviors and does not reliably negotiate AirPlay 2 WHA with the 32-byte `shk` in `SETUP Phase 2`.
   - Advertising Bit 41 ON while accepting `timingProtocol: PTP`, `NTP`, and `None` in `SETUP Phase 1` (returning `timingPort=0` for PTP and pacing locally) gives full AirPlay 2 compatibility without `nqptp`, root privileges, or UDP ports `319`/`320`.

2. **Picker icon (`speaker` / `homepod` / `airplay`) and the Bit 26 pre-auth/post-auth `/info` split**:
   - Side-by-side mDNS testing against a native Sonos One SL (`features=0x445F8A00,0x801C340`) showed that **Bit 26 (`0x04000000`, `FeatureAudioAES128MFiSAPv1`)** is the exact flag that switches macOS's Sound menu icon from the generic AirPlay icon to the **Hi-Fi speaker icon** (even without `manufacturer=Sonos`).
   - However, advertising Bit 26 in `GET /info` before pairing causes macOS to switch from FairPlay `/fp-setup` to hardware MFi **`POST /auth-setup` (`len=33`)**, which fails with `501 Not Implemented` without an MFi chip.
   - Clearing Bit 26 in *all* `GET /info` responses bypassed `/auth-setup` and played cleanly, **but** macOS immediately reverted the icon from speaker back to AirPlay once connected.
   - **Working solution** (default `icon: speaker`):
     - mDNS advertises Bit 26 **ON** (`0x445E4A00,0x1C340`).
     - Pre-auth (`encrypted=false`) `GET /info` (`cseq=0`) **clears** Bit 26 → macOS negotiates FairPlay `/fp-setup`.
     - Post-auth (`encrypted=true`) `GET /info` (`cseq=7`, after `/fp-setup` and `SETUP Phase 1`) **restores** Bit 26 → macOS keeps the Hi-Fi speaker icon during playback with zero `/auth-setup` calls and clean audio (`decryptFail=0 decodeFail=0`).
   - Alternate modes (`icon: homepod` / `icon: airplay` / `--icon`):
     - `homepod`: Bit 26 OFF (`0x405E4A00,0x1C340`), `model=AudioAccessory5,1` → HomePod mini icon (verified clean pairing and playback).
     - `airplay`: Bit 26 OFF (`0x405E4A00,0x1C340`), keeps Sonos model → generic AirPlay icon.

3. **macOS self-filtering of `.local.` hostnames & `lo0`**:
   - Testing with `dns-sd -R` registers services under the Mac's own hostname (`MacBook-Pro.local.`), which macOS hides from the Sound output picker as self.
   - `mdns.FormatAirPlayHost` assigns a unique `airsonos-<mac>.local.` hostname per virtual speaker, and `serviceIfaces` includes `lo0` on macOS so local A/AAAA lookups resolve immediately.

4. **`Content-Type` mismatch on `/pair-setup` and `/pair-verify`**:
   - macOS sends `POST /pair-setup` with `Content-Type: application/x-apple-binary-plist` even though the body is **HAP TLV8**. Always parse `/pair-setup` and `/pair-verify` bodies as TLV8 regardless of `Content-Type`.

5. **Parallel `/info` probes**:
   - Other Apple devices on the LAN periodically open concurrent TCP connections to `GET /info` while audio is playing. Each connection must run in its own goroutine and must never tear down `s.activeSession`.
