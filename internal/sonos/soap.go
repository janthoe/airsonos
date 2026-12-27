package sonos

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"airsonos/internal/telemetry"
)

// Metadata holds track or stream metadata embedded into DIDL-Lite.
type Metadata struct {
	Title       string
	RemoteTitle string
	Artist      string
	Album       string
	Genre       string
	Artwork     string
	Track       int
	Disc        int
	DurationMs  int
}

// BuildDIDL builds a DIDL-Lite XML string for Sonos SetAVTransportURI.
// All dynamic values are escaped using xml.EscapeText.
func BuildDIDL(uri, protocolInfo string, meta Metadata, streamType string) string {
	var b strings.Builder
	b.WriteString(`<DIDL-Lite xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/">`)
	b.WriteString(`<item id="1" parentID="0" restricted="1">`)

	if strings.EqualFold(streamType, "track") || meta.DurationMs > 0 {
		dur := meta.DurationMs
		if dur <= 0 {
			dur = 1
		}
		title := meta.Title
		if title == "" {
			title = "Streaming from AirSonos"
		}
		writeXMLTag(&b, "dc:title", title)
		writeXMLTag(&b, "dc:creator", meta.Artist)
		writeXMLTag(&b, "upnp:genre", meta.Genre)
		writeXMLTag(&b, "upnp:artist", meta.Artist)
		writeXMLTag(&b, "upnp:album", meta.Album)
		if meta.Track > 0 {
			writeXMLTag(&b, "upnp:originalTrackNumber", strconv.Itoa(meta.Track))
		}
		if meta.Disc > 0 {
			writeXMLTag(&b, "upnp:originalDiscNumber", strconv.Itoa(meta.Disc))
		}
		if meta.Artwork != "" {
			writeXMLTag(&b, "upnp:albumArtURI", meta.Artwork)
		}
		writeXMLTag(&b, "upnp:class", "object.item.audioItem.musicTrack")
		sec := dur / 1000
		rem := dur % 1000
		durStr := fmt.Sprintf("%d:%02d:%02d.%03d", sec/3600, (sec%3600)/60, sec%60, rem)
		b.WriteString(`<res duration="`)
		b.WriteString(xmlEscape(durStr))
		b.WriteString(`" protocolInfo="`)
		b.WriteString(xmlEscape(protocolInfo))
		b.WriteString(`">`)
		b.WriteString(xmlEscape(uri))
		b.WriteString(`</res>`)
	} else {
		title := meta.RemoteTitle
		if title == "" {
			title = "Streaming from AirSonos"
		}
		writeXMLTag(&b, "dc:title", title)
		writeXMLTag(&b, "dc:creator", "")
		writeXMLTag(&b, "upnp:album", "")
		writeXMLTag(&b, "upnp:channelName", title)
		writeXMLTag(&b, "upnp:channelNr", strconv.Itoa(meta.Track))
		if meta.Artwork != "" {
			writeXMLTag(&b, "upnp:albumArtURI", meta.Artwork)
		}
		writeXMLTag(&b, "upnp:class", "object.item.audioItem.audioBroadcast")
		b.WriteString(`<res protocolInfo="`)
		b.WriteString(xmlEscape(protocolInfo))
		b.WriteString(`">`)
		b.WriteString(xmlEscape(uri))
		b.WriteString(`</res>`)
	}

	b.WriteString(`</item></DIDL-Lite>`)
	return b.String()
}

func writeXMLTag(b *strings.Builder, tag, val string) {
	b.WriteByte('<')
	b.WriteString(tag)
	b.WriteByte('>')
	b.WriteString(xmlEscape(val))
	b.WriteString("</")
	b.WriteString(tag)
	b.WriteByte('>')
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// SOAPClient executes UPnP SOAP 1.1 actions against Sonos endpoints.
type SOAPClient struct {
	HTTP *http.Client
}

// NewSOAPClient creates a SOAPClient with bounded HTTP timeouts.
func NewSOAPClient() *SOAPClient {
	return &SOAPClient{
		HTTP: &http.Client{Timeout: 5 * time.Second},
	}
}

// Call invokes a SOAP action and returns the raw XML response body.
func (c *SOAPClient) Call(ctx context.Context, controlURL, serviceType, action string, args [][2]string) ([]byte, error) {
	if controlURL == "" || serviceType == "" {
		return nil, errors.New("missing SOAP controlURL or serviceType")
	}

	var env strings.Builder
	env.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	env.WriteString(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	env.WriteString(`<u:`)
	env.WriteString(action)
	env.WriteString(` xmlns:u="`)
	env.WriteString(xmlEscape(serviceType))
	env.WriteString(`">`)
	for _, arg := range args {
		writeXMLTag(&env, arg[0], arg[1])
	}
	env.WriteString(`</u:`)
	env.WriteString(action)
	env.WriteString(`></s:Body></s:Envelope>`)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL, strings.NewReader(env.String()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", fmt.Sprintf(`"%s#%s"`, serviceType, action))

	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		telemetry.ObserveSOAPRequest(action, "error", time.Since(start))
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		telemetry.ObserveSOAPRequest(action, "error", time.Since(start))
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		telemetry.ObserveSOAPRequest(action, "http_"+strconv.Itoa(resp.StatusCode), time.Since(start))
		return body, fmt.Errorf("SOAP %s HTTP %d", action, resp.StatusCode)
	}
	telemetry.ObserveSOAPRequest(action, "ok", time.Since(start))
	return body, nil
}

// ExtractXMLTag finds the first element matching localName and returns its unescaped text content.
func ExtractXMLTag(data []byte, localName string) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", false
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == localName {
			var txt string
			if err := dec.DecodeElement(&txt, &se); err != nil {
				return "", false
			}
			return html.UnescapeString(txt), true
		}
	}
}

// SetAVTransportURI sets the playback stream URI and DIDL-Lite metadata on Sonos.
func (c *SOAPClient) SetAVTransportURI(ctx context.Context, svc ServiceInfo, uri, protocolInfo string, meta Metadata, streamType string) error {
	didl := BuildDIDL(uri, protocolInfo, meta, streamType)
	_, err := c.Call(ctx, svc.ControlURL, svc.Type, "SetAVTransportURI", [][2]string{
		{"InstanceID", "0"},
		{"CurrentURI", uri},
		{"CurrentURIMetaData", didl},
	})
	return err
}

// Play starts playback on AVTransport.
func (c *SOAPClient) Play(ctx context.Context, svc ServiceInfo) error {
	_, err := c.Call(ctx, svc.ControlURL, svc.Type, "Play", [][2]string{
		{"InstanceID", "0"},
		{"Speed", "1"},
	})
	return err
}

// Stop stops playback on AVTransport.
func (c *SOAPClient) Stop(ctx context.Context, svc ServiceInfo) error {
	_, err := c.Call(ctx, svc.ControlURL, svc.Type, "Stop", [][2]string{
		{"InstanceID", "0"},
	})
	return err
}

// GetTransportInfo queries CurrentTransportState (e.g. PLAYING, STOPPED, PAUSED_PLAYBACK, TRANSITIONING).
func (c *SOAPClient) GetTransportInfo(ctx context.Context, svc ServiceInfo) (string, error) {
	body, err := c.Call(ctx, svc.ControlURL, svc.Type, "GetTransportInfo", [][2]string{
		{"InstanceID", "0"},
	})
	if err != nil {
		return "", err
	}
	state, ok := ExtractXMLTag(body, "CurrentTransportState")
	if !ok {
		return "", errors.New("CurrentTransportState missing from GetTransportInfo response")
	}
	return strings.TrimSpace(state), nil
}

// GetPositionInfo queries CurrentURI and RelTime from AVTransport.
func (c *SOAPClient) GetPositionInfo(ctx context.Context, svc ServiceInfo) (string, error) {
	body, err := c.Call(ctx, svc.ControlURL, svc.Type, "GetPositionInfo", [][2]string{
		{"InstanceID", "0"},
	})
	if err != nil {
		return "", err
	}
	uri, _ := ExtractXMLTag(body, "TrackURI")
	return strings.TrimSpace(uri), nil
}

// GetVolume queries Master channel volume [0..100].
func (c *SOAPClient) GetVolume(ctx context.Context, svc ServiceInfo) (int, error) {
	body, err := c.Call(ctx, svc.ControlURL, svc.Type, "GetVolume", [][2]string{
		{"InstanceID", "0"},
		{"Channel", "Master"},
	})
	if err != nil {
		return -1, err
	}
	vStr, ok := ExtractXMLTag(body, "CurrentVolume")
	if !ok {
		return -1, errors.New("CurrentVolume missing from GetVolume response")
	}
	return strconv.Atoi(strings.TrimSpace(vStr))
}

// SetVolume sets Master channel volume [0..100].
func (c *SOAPClient) SetVolume(ctx context.Context, svc ServiceInfo, volume int) error {
	if volume < 0 {
		volume = 0
	} else if volume > 100 {
		volume = 100
	}
	_, err := c.Call(ctx, svc.ControlURL, svc.Type, "SetVolume", [][2]string{
		{"InstanceID", "0"},
		{"Channel", "Master"},
		{"DesiredVolume", strconv.Itoa(volume)},
	})
	return err
}

// GetZoneGroupState queries ZoneGroupTopology for the raw ZoneGroupState XML payload.
func (c *SOAPClient) GetZoneGroupState(ctx context.Context, svc ServiceInfo) (string, error) {
	body, err := c.Call(ctx, svc.ControlURL, svc.Type, "GetZoneGroupState", nil)
	if err != nil {
		return "", err
	}
	state, ok := ExtractXMLTag(body, "ZoneGroupState")
	if !ok {
		return "", errors.New("ZoneGroupState missing from response")
	}
	return state, nil
}

// ActionQueue serializes transport actions per device and allows Stop to flush pending items.
type ActionQueue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	pending  []func(context.Context) error
	closed   bool
	inFlight bool
	done     chan struct{}
	onErr    func(error)
}

// NewActionQueue starts a dedicated serialized worker goroutine for transport actions.
func NewActionQueue(ctx context.Context, onErr func(error)) *ActionQueue {
	q := &ActionQueue{
		done:  make(chan struct{}),
		onErr: onErr,
	}
	q.cond = sync.NewCond(&q.mu)
	go q.run(ctx)
	return q
}

func (q *ActionQueue) run(ctx context.Context) {
	defer close(q.done)
	for {
		q.mu.Lock()
		for len(q.pending) == 0 && !q.closed {
			if ctx.Err() != nil {
				q.closed = true
				break
			}
			q.cond.Wait()
		}
		if len(q.pending) == 0 && q.closed {
			q.mu.Unlock()
			return
		}
		fn := q.pending[0]
		q.pending = q.pending[1:]
		q.inFlight = true
		q.mu.Unlock()

		if err := fn(ctx); err != nil && q.onErr != nil {
			q.onErr(err)
		}

		q.mu.Lock()
		q.inFlight = false
		q.cond.Broadcast()
		q.mu.Unlock()
	}
}

// Enqueue appends an action to run sequentially.
func (q *ActionQueue) Enqueue(fn func(context.Context) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.pending = append(q.pending, fn)
	q.cond.Signal()
}

// FlushAndEnqueue clears all queued (not-yet-started) actions and enqueues fn next (used by Stop).
func (q *ActionQueue) FlushAndEnqueue(fn func(context.Context) error) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0
	}
	dropped := len(q.pending)
	q.pending = q.pending[:0]
	if fn != nil {
		q.pending = append(q.pending, fn)
	}
	q.cond.Signal()
	return dropped
}

// InFlight reports whether an action is currently executing or queued.
func (q *ActionQueue) InFlight() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.inFlight || len(q.pending) > 0
}

// Close flushes queued work and waits for the worker to exit.
func (q *ActionQueue) Close() {
	q.mu.Lock()
	q.pending = nil
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
	<-q.done
}
