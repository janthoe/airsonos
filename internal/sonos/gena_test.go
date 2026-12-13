package sonos

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseLastChangeVolumeBoundaries(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		wantV  int
		wantOK bool
	}{
		{
			name:   "valid escaped Master volume",
			body:   `<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0"><e:property><LastChange>&lt;Event xmlns="urn:schemas-upnp-org:metadata-1-0/RCS/"&gt;&lt;InstanceID val="0"&gt;&lt;Volume channel="LF" val="10"/&gt;&lt;Volume channel="Master" val="42"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property></e:propertyset>`,
			wantV:  42,
			wantOK: true,
		},
		{
			name:   "zero and 100 boundaries (0)",
			body:   `<e:propertyset><e:property><LastChange>&lt;Event&gt;&lt;InstanceID val="0"&gt;&lt;Volume channel="Master" val="0"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property></e:propertyset>`,
			wantV:  0,
			wantOK: true,
		},
		{
			name:   "zero and 100 boundaries (100)",
			body:   `<e:propertyset><e:property><LastChange>&lt;Event&gt;&lt;InstanceID val="0"&gt;&lt;Volume channel="Master" val="100"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property></e:propertyset>`,
			wantV:  100,
			wantOK: true,
		},
		{
			name:   "non-Master channel only ignored",
			body:   `<e:propertyset><e:property><LastChange>&lt;Event&gt;&lt;InstanceID val="0"&gt;&lt;Volume channel="LF" val="55"/&gt;&lt;Volume channel="RF" val="55"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property></e:propertyset>`,
			wantOK: false,
		},
		{
			name:   "missing LastChange",
			body:   `<e:propertyset><e:property><Mute val="0"/></e:property></e:propertyset>`,
			wantOK: false,
		},
		{
			name:   "malformed XML inside LastChange",
			body:   `<e:propertyset><e:property><LastChange>&lt;broken</LastChange></e:property></e:propertyset>`,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, ok := ParseLastChangeVolume([]byte(tc.body))
			if ok != tc.wantOK || (ok && v != tc.wantV) {
				t.Fatalf("got (%d,%v) want (%d,%v)", v, ok, tc.wantV, tc.wantOK)
			}
		})
	}
}

func TestGENAServer_NotifyAndSubscribeRetryBounds(t *testing.T) {
	gotCh := make(chan struct {
		sid string
		vol int
	}, 1)

	g, err := NewGENAServer(net.IPv4(127, 0, 0, 1), func(sid string, volume int) {
		gotCh <- struct {
			sid string
			vol int
		}{sid, volume}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = g.Close(ctx)
	}()

	// Deliver a NOTIFY event to the callback server.
	body := `<e:propertyset><e:property><LastChange>&lt;Event&gt;&lt;InstanceID val="0"&gt;&lt;Volume channel="Master" val="27"/&gt;&lt;/InstanceID&gt;&lt;/Event&gt;</LastChange></e:property></e:propertyset>`
	req, err := http.NewRequest("NOTIFY", g.CallbackURL(), bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("SID", "uuid:sub-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("NOTIFY status=%d want 200", resp.StatusCode)
	}

	select {
	case ev := <-gotCh:
		if ev.sid != "uuid:sub-123" || ev.vol != 27 {
			t.Fatalf("unexpected callback event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for GENA callback")
	}

	// Verify Subscribe retries up to MaxSubscribeRetries (3) and succeeds on attempt 3.
	var attempts atomic.Int32
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("SID", "uuid:ok-sid")
		w.Header().Set("TIMEOUT", "Second-120")
		w.WriteHeader(http.StatusOK)
	}))
	defer subSrv.Close()

	sid, timeout, err := g.Subscribe(context.Background(), subSrv.URL, 120)
	if err != nil || sid != "uuid:ok-sid" || timeout != 120 {
		t.Fatalf("Subscribe got (%q,%d,%v)", sid, timeout, err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts=%d want 3", attempts.Load())
	}

	// Exceeding MaxSubscribeRetries fails cleanly.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()
	if _, _, err := g.Subscribe(context.Background(), failSrv.URL, 120); err == nil {
		t.Fatal("expected Subscribe error after MaxSubscribeRetries")
	}
}
