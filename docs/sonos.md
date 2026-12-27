# Lightweight Sonos S2 Streaming Spec

Specification of the Sonos S2 UPnP/SSDP/SOAP/GENA integration implemented in [`internal/sonos`](../internal/sonos) and orchestrated by [`internal/bridge`](../internal/bridge).

## 1. SSDP Discovery (`internal/sonos/discovery.go`)

- **Multicast group**: `239.255.255.250:1900`.
- **Search target (`ST`)**: `urn:schemas-upnp-org:device:ZonePlayer:1`.
- **Modes**:
  - **Active `M-SEARCH`**: Run at startup and every `30s` (`discoveryInterval`).
  - **Passive multicast listener**: Processes `ssdp:alive`, `ssdp:byebye`, and group-update `NOTIFY` messages continuously.
  - **One-shot discovery (`-i <file>`)**: Searches for `4s` (bounded by a `6s` context), writes discovered players to YAML, and exits without starting AirPlay or the telemetry server.

## 2. Sonos S2 Eligibility Gate

Every discovered location URL is fetched over HTTP (`3s` timeout) and validated by `sonos.ParseDescriptionXML`:

1. `<swGen>` must exist and parse to **`>= 2`** (Sonos S1 and non-Sonos UPnP devices are rejected).
2. The device or a nested sub-device must have `deviceType` starting with `urn:schemas-upnp-org:device:MediaRenderer`.
3. All three UPnP services must have resolved control URLs:
   - `urn:schemas-upnp-org:service:AVTransport`
   - `urn:schemas-upnp-org:service:RenderingControl`
   - `urn:schemas-upnp-org:service:ZoneGroupTopology`
4. `<UDN>` must be non-empty.

**Display naming**: AirSonos prefers Sonos `ZoneName` / `roomName` over `friendlyName` (which often includes IP addresses and model strings), formatted with `-N` (default `"%s+"`, safely replacing `%s` without treating `%` in room names as format verbs).

## 3. Grouping & Topology (`internal/sonos/topology.go`)

- AirSonos calls `ZoneGroupTopology#GetZoneGroupState` at startup, every `30s`, and on group-update SSDP events.
- `ParseZoneGroupState` matches the device UUID (stripping any leading `uuid:`) against each `<ZoneGroup>`'s `Coordinator` attribute:
  - **Standalone / coordinator**: `isSlave = false` → advertises a virtual AirPlay speaker.
  - **Grouped slave**: `isSlave = true` → withdraws/suppresses its AirPlay advertisement so only the group coordinator appears in the AirPlay picker. Audio streamed to the coordinator is replicated to all grouped slaves natively by Sonos.
  - **Slave whose coordinator is not yet discovered**: returns `masterUDN = myUDN`, `isSlave = true` (stays suppressed until coordinator appears).
- **Group volume scaling (`ScaleGroupVolumes`)**: When adjusting a coordinator's volume, member volumes are scaled in `float64` to avoid integer truncation sticking quiet speakers at `0`.

## 4. UPnP SOAP 1.1 Control (`internal/sonos/soap.go`)

All outbound actions use `HTTP POST` to the service's `controlURL` with:
- `Content-Type: text/xml; charset="utf-8"`
- `SOAPACTION: "<serviceType>#<action>"`
- `5s` HTTP client timeout, `1 MiB` response body cap
- All dynamic values XML-escaped with `xml.EscapeText`
- Prometheus metrics recorded per action (`airsonos_sonos_soap_requests_total{action,status}` and native histogram `airsonos_sonos_soap_duration_seconds{action}`).

| Service | Action | Purpose |
| --- | --- | --- |
| `AVTransport` | `SetAVTransportURI` | Sets `CurrentURI` and `CurrentURIMetaData` (DIDL-Lite). |
| `AVTransport` | `Play` | Starts playback of the configured HTTP stream. |
| `AVTransport` | `Stop` | Stops playback on `FLUSH` / `TEARDOWN` / shutdown. |
| `AVTransport` | `GetTransportInfo` | Polled every `500ms` to detect external stop/pause/play transitions. |
| `AVTransport` | `GetPositionInfo` | Reads current playback position/URI metadata. |
| `RenderingControl` | `GetVolume` | Reads initial `Master` volume (`0..100`). |
| `RenderingControl` | `SetVolume` | Sets `Master` volume (clamped to `max_volume`, `0..100`). |
| `ZoneGroupTopology` | `GetZoneGroupState` | Resolves group coordinator vs slave membership. |

### Stream URI & `protocolInfo`

When playback starts, `bridge.Manager` passes:

- **URI**: `http://<hostIP>:<httpPort>/stream-<seq>.<ext>` (where `<seq>` increments per play session so Sonos treats restarts as fresh streams).
- **`protocolInfo`**:
  - FLAC (default): `http-get:*:audio/flac:*` (`.flac`)
  - WAV: `http-get:*:audio/wav:*` (`.wav`)

### DIDL-Lite Metadata (`BuildDIDL`)

- **`stream_type: broadcast` (default)**: `upnp:class` is `object.item.audioItem.audioBroadcast`; sets `dc:title`, `upnp:channelName`, `upnp:channelNr`, and optional `upnp:albumArtURI`. No `duration` attribute on `<res>`.
- **`stream_type: track`** (or when `DurationMs > 0`): `upnp:class` is `object.item.audioItem.musicTrack`; populates `dc:title`, `dc:creator`, `upnp:artist`, `upnp:album`, `upnp:genre`, optional track/disc numbers, optional `upnp:albumArtURI`, and `<res duration="H:MM:SS.mmm" ...>`.

### Serialized `ActionQueue`

Each managed player owns a FIFO `sonos.ActionQueue` goroutine. All SOAP commands for that player run sequentially so `SetAVTransportURI` → `Play` cannot be overtaken by a concurrent `Stop` or `SetVolume`.

## 5. GENA Eventing (`internal/sonos/gena.go`)

- `GENAServer` binds `http://<hostIP>:<ephemeral>/gena` to receive UPnP `NOTIFY` callbacks.
- **Subscribe**: Sends `SUBSCRIBE` with `CALLBACK: <http://<hostIP>:<port>/gena>`, `NT: upnp:event`, `TIMEOUT: Second-120` (up to `MaxSubscribeRetries = 3` attempts).
- **Renew**: Renewed by the per-device poll loop at `timeout / 2` (`60s` for a `120s` timeout).
- **Unsubscribe**: Sent during graceful shutdown (`Manager.Stop()`).
- **Parsing (`ParseLastChangeVolume`)**: Extracts `<LastChange>` inner XML, HTML-unescapes it, and reads `<Volume channel="Master" val="..."/>`. Non-`Master` channels (`LF`, `RF`) are ignored.
- **Metrics**: Each inbound request increments `airsonos_sonos_gena_notifications_total{status}` (`200`, `400`, or `405`).

## 6. Sonos Playback Quirks & Trade-offs

- **HTTP `HEAD` probes**: Sonos often sends `HEAD` before `GET`; returning headers with no `Content-Length` and not starting/waking the stream avoids premature state transitions.
- **`Range` reconnects**: Sonos may reconnect mid-stream with `Range: bytes=N-`; the 2 MiB circular cache in `internal/httpstream` satisfies these seamlessly with `206 Partial Content`.
- **Internal HTTP prebuffer (~1–3s)**: Sonos buffers incoming HTTP audio before rendering, which prevents phase-locked playback alongside HomePods or native AirPlay 2 speakers. This is inherent to UPnP HTTP pull streaming.
- **FLAC silence compression**: Because digital silence compresses into tiny ~18-byte FLAC frames, feeding silence does not advance Sonos's byte-based prebuffer—which is why AirSonos skips silent prefill for FLAC.
