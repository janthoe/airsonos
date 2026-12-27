package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func timePtr(t time.Time) *time.Time { return &t }

func TestShouldRelease(t *testing.T) {
	now := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)
	lastSched := time.Date(2027, 1, 1, 9, 5, 0, 0, time.UTC)

	tests := []struct {
		name      string
		latestRel *time.Time
		lastSched *time.Time
		force     bool
		want      bool
	}{
		{"prior scheduled release only", timePtr(time.Date(2027, 1, 1, 9, 1, 0, 0, time.UTC)), timePtr(lastSched), false, true},
		{"manual release after last scheduled run", timePtr(time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)), timePtr(lastSched), false, false},
		{"first run with recent release under 27d", timePtr(time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)), nil, false, false},
		{"first run with old release over 27d", timePtr(time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)), nil, false, true},
		{"no prior release", nil, nil, false, true},
		{"forced despite recent release", timePtr(time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC)), timePtr(lastSched), true, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := shouldRelease(tc.latestRel, tc.lastSched, now, tc.force)
			if got != tc.want {
				t.Fatalf("shouldRelease() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvaluateGate_HTTP(t *testing.T) {
	now := time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)
	var releaseStatus int
	var releaseBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/janthoe/airsonos/releases/latest":
			w.WriteHeader(releaseStatus)
			_, _ = w.Write([]byte(releaseBody))
		case "/repos/janthoe/airsonos/actions/workflows/release-please.yml/runs":
			// Run 999 is the current run and must be ignored.
			_, _ = w.Write([]byte(`{"workflow_runs":[
				{"id":999,"updated_at":"2027-02-01T09:00:00Z"},
				{"id":100,"updated_at":"2027-01-01T09:05:00Z"}
			]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Release happened after prior scheduled run (100) -> skip.
	releaseStatus = http.StatusOK
	releaseBody = `{"published_at":"2027-01-15T12:00:00Z"}`
	ok, _, err := evaluateGate(context.Background(), srv.Client(), srv.URL, "tok", "janthoe/airsonos", defaultWorkflowFile, 999, false, now)
	if err != nil || ok {
		t.Fatalf("expected (false, nil) for recent release, got (%v, %v)", ok, err)
	}

	// No releases yet (404) -> release.
	releaseStatus = http.StatusNotFound
	releaseBody = `{}`
	ok, _, err = evaluateGate(context.Background(), srv.Client(), srv.URL, "tok", "janthoe/airsonos", defaultWorkflowFile, 999, false, now)
	if err != nil || !ok {
		t.Fatalf("expected (true, nil) for 404 latest release, got (%v, %v)", ok, err)
	}

	// Verify GITHUB_OUTPUT writer.
	outPath := filepath.Join(t.TempDir(), "gh_output")
	if err := writeGitHubOutput(outPath, true); err != nil {
		t.Fatalf("writeGitHubOutput(true): %v", err)
	}
	if err := writeGitHubOutput(outPath, false); err != nil {
		t.Fatalf("writeGitHubOutput(false): %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	const want = "should_release=true\nshould_release=false\n"
	if string(got) != want {
		t.Fatalf("GITHUB_OUTPUT = %q, want %q", string(got), want)
	}
}
