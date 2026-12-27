package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

func TestServerHealthzAndMetrics(t *testing.T) {
	var ready atomic.Bool
	srv, err := NewServer(ServerConfig{
		Addr:    "127.0.0.1:0",
		Version: "test-1.0.0",
		HealthCheck: func() (bool, PlayerStats) {
			if !ready.Load() {
				return false, PlayerStats{}
			}
			return true, PlayerStats{
				Coordinators: 2,
				Slaves:       1,
				Disabled:     3,
				Streaming:    1,
			}
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}()

	baseURL := "http://" + srv.Addr()
	client := &http.Client{Timeout: 2 * time.Second}

	// Unhealthy while starting -> 503.
	resp, err := client.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz (starting): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /healthz (starting) status = %d, want 503", resp.StatusCode)
	}
	var startHR healthResponse
	if err := json.Unmarshal(body, &startHR); err != nil || startHR.Status != "starting" {
		t.Fatalf("GET /healthz (starting) body = %q, err = %v", string(body), err)
	}

	// Healthy -> 200 with player stats JSON.
	ready.Store(true)
	resp, err = client.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz (ok): %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz (ok) status = %d, want 200", resp.StatusCode)
	}
	var okHR healthResponse
	if err := json.Unmarshal(body, &okHR); err != nil {
		t.Fatalf("decode /healthz JSON: %v", err)
	}
	if okHR.Status != "ok" || okHR.Coordinators != 2 || okHR.Slaves != 1 || okHR.Disabled != 3 || okHR.Streaming != 1 {
		t.Fatalf("unexpected /healthz payload: %+v", okHR)
	}

	// HEAD /healthz -> 200 with empty body.
	resp, err = client.Head(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("HEAD /healthz: %v", err)
	}
	headBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD /healthz status=%d bodyLen=%d", resp.StatusCode, len(headBody))
	}

	// POST /healthz -> 405.
	resp, err = client.Post(baseURL+"/healthz", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want 405", resp.StatusCode)
	}

	// Populate shared collectors so counter/histogram vecs emit series in /metrics.
	ObserveStreamRequest("GET", "200")
	IncStreamActiveConn()
	AddStreamBytesWritten(512)
	AddStreamBytesSent(256)
	IncStreamRangeRequest()
	IncStreamBufferOverrun()
	DecStreamActiveConn()
	ObserveSOAPRequest("Play", "ok", 10*time.Millisecond)
	ObserveGENANotify("200")

	resp, err = client.Get(baseURL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	metricsBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
	}
	text := string(metricsBody)

	required := []string{
		"go_goroutines",
		"go_memstats_alloc_bytes",
		`airsonos_build_info{version="test-1.0.0"} 1`,
		`airsonos_players{role="coordinator"} 2`,
		`airsonos_players{role="slave"} 1`,
		`airsonos_players{role="disabled"} 3`,
		"airsonos_players_streaming 1",
		"airsonos_http_requests_total",
		"airsonos_http_request_duration_seconds",
		"airsonos_http_stream_requests_total",
		"airsonos_http_stream_bytes_sent_total",
		"airsonos_sonos_soap_requests_total",
		"airsonos_sonos_gena_notifications_total",
	}
	for _, want := range required {
		if !strings.Contains(text, want) {
			t.Errorf("GET /metrics missing %q", want)
		}
	}

	// Verify timing metrics are exported as native histograms over protobuf exposition.
	req, err := http.NewRequest(http.MethodGet, baseURL+"/metrics", nil)
	if err != nil {
		t.Fatalf("build protobuf /metrics request: %v", err)
	}
	req.Header.Set("Accept", "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /metrics (protobuf): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics (protobuf) status = %d, want 200", resp.StatusCode)
	}

	dec := expfmt.NewDecoder(resp.Body, expfmt.ResponseFormat(resp.Header))
	families := make(map[string]*dto.MetricFamily)
	for {
		var mf dto.MetricFamily
		if err := dec.Decode(&mf); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode protobuf metric family: %v", err)
		}
		families[mf.GetName()] = &mf
	}

	for _, name := range []string{
		"airsonos_http_request_duration_seconds",
		"airsonos_sonos_soap_duration_seconds",
	} {
		mf, ok := families[name]
		if !ok || len(mf.GetMetric()) == 0 {
			t.Fatalf("protobuf /metrics missing samples for %q", name)
		}
		var foundPositive bool
		for _, m := range mf.GetMetric() {
			h := m.GetHistogram()
			if h == nil {
				t.Fatalf("metric %q is not a histogram", name)
			}
			if h.GetSchema() <= 0 {
				t.Errorf("metric %q schema = %d, want > 0 (native histogram)", name, h.GetSchema())
			}
			if len(h.GetBucket()) != 0 {
				t.Errorf("metric %q has %d classic buckets, want 0", name, len(h.GetBucket()))
			}
			if len(h.GetPositiveSpan()) > 0 {
				foundPositive = true
			}
		}
		if !foundPositive {
			t.Errorf("metric %q has no positive sparse spans (expected non-zero observation)", name)
		}
	}
}

func TestNewServerIsolatedRegistries(t *testing.T) {
	srv1, err := NewServer(ServerConfig{Addr: "127.0.0.1:0", Version: "v1"})
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv1.Close(ctx)
	}()

	srv2, err := NewServer(ServerConfig{Addr: "127.0.0.1:0", Version: "v2"})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv2.Close(ctx)
	}()
}
