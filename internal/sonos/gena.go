package sonos

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"airsonos/internal/telemetry"
)

const MaxSubscribeRetries = 3

// ParseLastChangeVolume extracts the Master channel Volume from a GENA LastChange NOTIFY body.
// Ignores non-Master channels (e.g. LF, RF) and returns (0, false) if absent or malformed.
func ParseLastChangeVolume(body []byte) (int, bool) {
	inner, ok := ExtractXMLTag(body, "LastChange")
	if !ok || strings.TrimSpace(inner) == "" {
		return 0, false
	}

	dec := xml.NewDecoder(strings.NewReader(html.UnescapeString(inner)))
	for {
		tok, err := dec.Token()
		if err != nil {
			return 0, false
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, "Volume") {
			continue
		}

		var channel, val string
		for _, attr := range se.Attr {
			if strings.EqualFold(attr.Name.Local, "channel") {
				channel = attr.Value
			} else if strings.EqualFold(attr.Name.Local, "val") {
				val = attr.Value
			}
		}
		if strings.EqualFold(channel, "Master") && val != "" {
			v, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil {
				return 0, false
			}
			return v, true
		}
	}
}

// GENACallback is invoked when a subscribed RenderingControl service emits a Master volume change.
type GENACallback func(sid string, volume int)

// GENAServer receives UPnP GENA NOTIFY HTTP requests and manages subscriptions.
type GENAServer struct {
	mu      sync.RWMutex
	ln      net.Listener
	srv     *http.Server
	baseURL string
	client  *http.Client
	cb      GENACallback
}

// NewGENAServer starts an HTTP listener on bindIP:0 for UPnP GENA NOTIFY callbacks.
func NewGENAServer(bindIP net.IP, cb GENACallback) (*GENAServer, error) {
	ipStr := "0.0.0.0"
	if bindIP != nil {
		ipStr = bindIP.String()
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(ipStr, "0"))
	if err != nil {
		return nil, err
	}

	g := &GENAServer{
		ln:      ln,
		baseURL: fmt.Sprintf("http://%s/gena", ln.Addr().String()),
		client:  &http.Client{Timeout: 5 * time.Second},
		cb:      cb,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/gena", g.handleNotify)
	g.srv = &http.Server{Handler: mux}
	go func() {
		_ = g.srv.Serve(ln)
	}()

	return g, nil
}

// CallbackURL returns the full HTTP URL advertised in GENA SUBSCRIBE CALLBACK headers.
func (g *GENAServer) CallbackURL() string {
	return g.baseURL
}

// Close shuts down the GENA HTTP callback server.
func (g *GENAServer) Close(ctx context.Context) error {
	return g.srv.Shutdown(ctx)
}

func (g *GENAServer) handleNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method != "NOTIFY" {
		telemetry.ObserveGENANotify("405")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		telemetry.ObserveGENANotify("400")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	sid := strings.TrimSpace(r.Header.Get("SID"))
	if vol, ok := ParseLastChangeVolume(body); ok {
		g.mu.RLock()
		cb := g.cb
		g.mu.RUnlock()
		if cb != nil {
			cb(sid, vol)
		}
	}
	telemetry.ObserveGENANotify("200")
	w.WriteHeader(http.StatusOK)
}

// Subscribe sends a UPnP GENA SUBSCRIBE request (with up to MaxSubscribeRetries attempts)
// and returns the assigned SID and negotiated timeout seconds.
func (g *GENAServer) Subscribe(ctx context.Context, eventURL string, timeoutSec int) (sid string, actualTimeout int, err error) {
	if eventURL == "" {
		return "", 0, fmt.Errorf("empty eventURL")
	}
	if timeoutSec <= 0 {
		timeoutSec = 120
	}

	for attempt := 0; attempt < MaxSubscribeRetries; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, "SUBSCRIBE", eventURL, bytes.NewReader(nil))
		if reqErr != nil {
			return "", 0, reqErr
		}
		req.Header.Set("CALLBACK", "<"+g.baseURL+">")
		req.Header.Set("NT", "upnp:event")
		req.Header.Set("TIMEOUT", fmt.Sprintf("Second-%d", timeoutSec))

		resp, doErr := g.client.Do(req)
		if doErr != nil {
			err = doErr
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			sid = strings.TrimSpace(resp.Header.Get("SID"))
			actualTimeout = parseTimeoutHeader(resp.Header.Get("TIMEOUT"), timeoutSec)
			if sid == "" {
				err = fmt.Errorf("SUBSCRIBE missing SID header")
				continue
			}
			return sid, actualTimeout, nil
		}
		err = fmt.Errorf("SUBSCRIBE HTTP %d", resp.StatusCode)
	}

	return "", 0, err
}

// Renew refreshes an existing GENA subscription SID.
func (g *GENAServer) Renew(ctx context.Context, eventURL, sid string, timeoutSec int) (int, error) {
	if eventURL == "" || sid == "" {
		return 0, fmt.Errorf("missing eventURL or SID")
	}
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	req, err := http.NewRequestWithContext(ctx, "SUBSCRIBE", eventURL, bytes.NewReader(nil))
	if err != nil {
		return 0, err
	}
	req.Header.Set("SID", sid)
	req.Header.Set("TIMEOUT", fmt.Sprintf("Second-%d", timeoutSec))

	resp, err := g.client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("RENEW HTTP %d", resp.StatusCode)
	}
	return parseTimeoutHeader(resp.Header.Get("TIMEOUT"), timeoutSec), nil
}

// Unsubscribe cancels an active GENA subscription SID.
func (g *GENAServer) Unsubscribe(ctx context.Context, eventURL, sid string) error {
	if eventURL == "" || sid == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "UNSUBSCRIBE", eventURL, bytes.NewReader(nil))
	if err != nil {
		return err
	}
	req.Header.Set("SID", sid)

	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

func parseTimeoutHeader(h string, fallback int) int {
	h = strings.TrimSpace(h)
	if len(h) > 7 && strings.EqualFold(h[:7], "Second-") {
		if v, err := strconv.Atoi(strings.TrimSpace(h[7:])); err == nil && v > 0 {
			return v
		}
	}
	return fallback
}
