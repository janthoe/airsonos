package sonos

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildDIDL_EscapingAndStreamTypes(t *testing.T) {
	meta := Metadata{
		Title:       `Rock & Roll <Live> "Unplugged" '26`,
		RemoteTitle: `AirSonos & Friends <Live>`,
		Artist:      `AC/DC & Co`,
		Album:       `Back <In> Black`,
		Artwork:     `http://192.168.1.10:5000/art.jpg?a=1&b=2`,
		Track:       3,
	}

	t.Run("broadcast mode", func(t *testing.T) {
		didl := BuildDIDL("http://192.168.1.10:5000/stream-0.flac?q=1&x=2", "http-get:*:audio/flac:*", meta, "broadcast")
		if strings.Contains(didl, "xmlns:dlna") {
			t.Fatalf("didl must not include xmlns:dlna: %s", didl)
		}
		if !strings.Contains(didl, "object.item.audioItem.audioBroadcast") {
			t.Fatalf("expected audioBroadcast class: %s", didl)
		}
		if !strings.Contains(didl, "AirSonos &amp; Friends &lt;Live&gt;") {
			t.Fatalf("expected escaped RemoteTitle: %s", didl)
		}
		if !strings.Contains(didl, "http://192.168.1.10:5000/stream-0.flac?q=1&amp;x=2") {
			t.Fatalf("expected escaped URI: %s", didl)
		}
		// Must parse as valid XML.
		var doc any
		if err := xml.Unmarshal([]byte(didl), &doc); err != nil {
			t.Fatalf("invalid DIDL XML: %v", err)
		}
	})

	t.Run("track mode without artwork", func(t *testing.T) {
		metaNoArt := meta
		metaNoArt.Artwork = ""
		didl := BuildDIDL("http://192.168.1.10:5000/stream-1.wav", "http-get:*:audio/wav:*", metaNoArt, "track")
		if !strings.Contains(didl, "object.item.audioItem.musicTrack") {
			t.Fatalf("expected musicTrack class: %s", didl)
		}
		if !strings.Contains(didl, `duration="0:00:00.001"`) {
			t.Fatalf("expected 1ms duration on track mode: %s", didl)
		}
		if strings.Contains(didl, "albumArtURI") {
			t.Fatalf("unexpected albumArtURI when Artwork is empty: %s", didl)
		}
		var doc any
		if err := xml.Unmarshal([]byte(didl), &doc); err != nil {
			t.Fatalf("invalid DIDL XML: %v", err)
		}
	})
}

func TestSOAPClient_RoundTrip(t *testing.T) {
	var gotAction string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAction = r.Header.Get("SOAPACTION")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = w.Write([]byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
<CurrentTransportState>PLAYING</CurrentTransportState>
</u:GetTransportInfoResponse></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	client := NewSOAPClient()
	svc := ServiceInfo{Type: "urn:schemas-upnp-org:service:AVTransport:1", ControlURL: srv.URL}
	state, err := client.GetTransportInfo(context.Background(), svc)
	if err != nil {
		t.Fatal(err)
	}
	if state != "PLAYING" {
		t.Fatalf("state=%q want PLAYING", state)
	}
	if gotAction != `"urn:schemas-upnp-org:service:AVTransport:1#GetTransportInfo"` {
		t.Fatalf("unexpected SOAPACTION %q", gotAction)
	}
	if !strings.Contains(gotBody, "<InstanceID>0</InstanceID>") {
		t.Fatalf("unexpected SOAP body %s", gotBody)
	}
}

func TestActionQueue_FlushOnStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	q := NewActionQueue(ctx, nil)
	defer q.Close()

	startedFirst := make(chan struct{})
	releaseFirst := make(chan struct{})

	var mu sync.Mutex
	var executed []string

	q.Enqueue(func(context.Context) error {
		close(startedFirst)
		<-releaseFirst
		mu.Lock()
		executed = append(executed, "first")
		mu.Unlock()
		return nil
	})
	<-startedFirst

	// Queue two actions behind the in-flight one, then flush with Stop.
	q.Enqueue(func(context.Context) error {
		mu.Lock()
		executed = append(executed, "dropped1")
		mu.Unlock()
		return nil
	})
	q.Enqueue(func(context.Context) error {
		mu.Lock()
		executed = append(executed, "dropped2")
		mu.Unlock()
		return nil
	})

	stopDone := make(chan struct{})
	dropped := q.FlushAndEnqueue(func(context.Context) error {
		mu.Lock()
		executed = append(executed, "stop")
		mu.Unlock()
		close(stopDone)
		return nil
	})
	if dropped != 2 {
		t.Fatalf("dropped=%d want 2", dropped)
	}

	close(releaseFirst)
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flushed Stop action")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(executed) != 2 || executed[0] != "first" || executed[1] != "stop" {
		t.Fatalf("unexpected execution order: %v", executed)
	}
}
