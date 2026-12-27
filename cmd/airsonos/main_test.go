package main

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"airsonos/internal/telemetry"
)

func TestRun_FailFastMissingFFmpegForAirPlay2(t *testing.T) {
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	if code := run([]string{"-x", missingCfg, "--ffmpeg", "/nonexistent/ffmpeg-binary"}); code != 1 {
		t.Fatalf("run with missing ffmpeg exited %d, want 1", code)
	}
}

func TestRun_InvalidProtocolReturnsError(t *testing.T) {
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	if code := run([]string{"-x", missingCfg, "-p", "invalid"}); code != 1 {
		t.Fatalf("run with invalid protocol exited %d, want 1", code)
	}
}

func TestRun_InvalidIconReturnsError(t *testing.T) {
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	if code := run([]string{"-x", missingCfg, "--icon", "invalid"}); code != 1 {
		t.Fatalf("run with invalid icon exited %d, want 1", code)
	}
}

func TestRun_InvalidMetricsAddrReturnsError(t *testing.T) {
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	if code := run([]string{"-x", missingCfg, "--metrics-addr", "not-a-host-port"}); code != 1 {
		t.Fatalf("run with invalid metrics_addr exited %d, want 1", code)
	}
}

func TestHealthCheckURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{":9490", "http://127.0.0.1:9490/healthz", false},
		{"0.0.0.0:9490", "http://127.0.0.1:9490/healthz", false},
		{"[::]:9490", "http://127.0.0.1:9490/healthz", false},
		{"127.0.0.1:9491", "http://127.0.0.1:9491/healthz", false},
		{"[::1]:9491", "http://[::1]:9491/healthz", false},
		{"invalid", "", true},
	}

	for _, tc := range tests {
		got, err := healthCheckURL(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("healthCheckURL(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("healthCheckURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRun_HealthCheck(t *testing.T) {
	var ready atomic.Bool
	srv, err := telemetry.NewServer(telemetry.ServerConfig{
		Addr:    "127.0.0.1:0",
		Version: "test",
		HealthCheck: func() (bool, telemetry.PlayerStats) {
			return ready.Load(), telemetry.PlayerStats{}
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

	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")

	if code := run([]string{"-x", missingCfg, "--healthcheck", "--metrics-addr", srv.Addr()}); code != 1 {
		t.Fatalf("healthcheck while starting exited %d, want 1", code)
	}

	ready.Store(true)
	if code := run([]string{"-x", missingCfg, "--healthcheck", "--metrics-addr", srv.Addr()}); code != 0 {
		t.Fatalf("healthcheck while ready exited %d, want 0", code)
	}

	if code := run([]string{"-x", missingCfg, "--healthcheck", "--metrics-addr", "off"}); code != 1 {
		t.Fatalf("healthcheck when disabled exited %d, want 1", code)
	}
}

func TestRun_HelpReturnsZero(t *testing.T) {
	if code := run([]string{"-h"}); code != 0 {
		t.Fatalf("run -h exited %d, want 0", code)
	}
}
