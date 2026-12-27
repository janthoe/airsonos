package main

import (
	"path/filepath"
	"testing"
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

func TestRun_HelpReturnsZero(t *testing.T) {
	if code := run([]string{"-h"}); code != 0 {
		t.Fatalf("run -h exited %d, want 0", code)
	}
}
