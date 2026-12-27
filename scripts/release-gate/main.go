// Command release-gate decides whether the scheduled monthly Release Please
// workflow should proceed with merging and publishing a release.
//
// It compares the latest GitHub Release timestamp against the completion time
// (updated_at) of the most recent prior completed scheduled run of the workflow
// (falling back to now - 27 days when no prior scheduled run exists). If a
// release has already been published after that cutoff, it outputs
// should_release=false so the workflow skips cleanly; otherwise it outputs
// should_release=true. A missing latest release (HTTP 404) or FORCE=true also
// yields should_release=true.
//
// Environment variables:
//   - REPO / GITHUB_REPOSITORY: target repository in "owner/name" format (required unless FORCE=true)
//   - GH_TOKEN / GITHUB_TOKEN: GitHub API bearer token (optional for public repos)
//   - RUN_ID / GITHUB_RUN_ID: current workflow run ID excluded from prior-run lookup
//   - FORCE: set to "true" to bypass API checks and force should_release=true
//   - GITHUB_API_URL: GitHub REST API base URL (default: https://api.github.com)
//   - WORKFLOW_FILE: workflow filename to inspect (default: release-please.yml)
//   - GITHUB_OUTPUT: file path to append "should_release=true|false" (optional)
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultFallbackWindow = 27 * 24 * time.Hour
	defaultAPIBase        = "https://api.github.com"
	defaultWorkflowFile   = "release-please.yml"
	httpTimeout           = 15 * time.Second
)

// shouldRelease evaluates whether a scheduled release should proceed given the
// latest published release time, the last completed scheduled run time, the
// current time, and an optional force override. It returns the decision along
// with a human-readable reason for workflow logs.
func shouldRelease(latestReleaseAt, lastSchedAt *time.Time, now time.Time, force bool) (bool, string) {
	if force {
		return true, "forced"
	}
	if latestReleaseAt == nil {
		return true, "no prior release"
	}
	cutoff := now.Add(-defaultFallbackWindow)
	if lastSchedAt != nil {
		cutoff = *lastSchedAt
	}
	if latestReleaseAt.After(cutoff) {
		return false, fmt.Sprintf("release %s is newer than cutoff %s", latestReleaseAt.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
	}
	return true, fmt.Sprintf("no release since cutoff %s (latest=%s)", cutoff.UTC().Format(time.RFC3339), latestReleaseAt.UTC().Format(time.RFC3339))
}

// doGitHubGET executes a GitHub REST API GET request with standard JSON and
// API-version headers, attaching a bearer token when non-empty.
func doGitHubGET(ctx context.Context, client *http.Client, url, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return client.Do(req)
}

// fetchLatestReleaseTime queries /repos/{repo}/releases/latest and returns the
// release's published_at timestamp (falling back to created_at). It returns
// (nil, nil) if the repository has no published releases yet (HTTP 404).
func fetchLatestReleaseTime(ctx context.Context, client *http.Client, apiBase, token, repo string) (*time.Time, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(apiBase, "/"), repo)
	resp, err := doGitHubGET(ctx, client, url, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("releases/latest HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel struct {
		PublishedAt string `json:"published_at"`
		CreatedAt   string `json:"created_at"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("decode latest release: %w", err)
	}
	raw := rel.PublishedAt
	if raw == "" {
		raw = rel.CreatedAt
	}
	if raw == "" {
		return nil, nil
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("parse release timestamp %q: %w", raw, err)
	}
	return &ts, nil
}

// fetchLastScheduledRunTime returns the newest updated_at timestamp among
// completed scheduled runs of workflowFile, excluding currentRunID. It returns
// (nil, nil) when no prior completed scheduled run is found.
func fetchLastScheduledRunTime(ctx context.Context, client *http.Client, apiBase, token, repo, workflowFile string, currentRunID int64) (*time.Time, error) {
	url := fmt.Sprintf("%s/repos/%s/actions/workflows/%s/runs?event=schedule&status=completed&per_page=20",
		strings.TrimRight(apiBase, "/"), repo, workflowFile)
	resp, err := doGitHubGET(ctx, client, url, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("workflow runs HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var data struct {
		WorkflowRuns []struct {
			ID        int64  `json:"id"`
			UpdatedAt string `json:"updated_at"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode workflow runs: %w", err)
	}

	var latest *time.Time
	for _, r := range data.WorkflowRuns {
		if r.ID == currentRunID || r.UpdatedAt == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, r.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse workflow run timestamp %q: %w", r.UpdatedAt, err)
		}
		if latest == nil || ts.After(*latest) {
			t := ts
			latest = &t
		}
	}
	return latest, nil
}

// evaluateGate queries GitHub for the latest release and prior scheduled run
// timestamps and delegates the decision to shouldRelease. When force is true,
// no API calls are made.
func evaluateGate(ctx context.Context, client *http.Client, apiBase, token, repo, workflowFile string, currentRunID int64, force bool, now time.Time) (bool, string, error) {
	if force {
		return true, "forced", nil
	}
	if strings.TrimSpace(repo) == "" {
		return false, "", fmt.Errorf("missing REPO / GITHUB_REPOSITORY")
	}
	latestRel, err := fetchLatestReleaseTime(ctx, client, apiBase, token, repo)
	if err != nil {
		return false, "", err
	}
	lastSched, err := fetchLastScheduledRunTime(ctx, client, apiBase, token, repo, workflowFile, currentRunID)
	if err != nil {
		return false, "", err
	}
	ok, reason := shouldRelease(latestRel, lastSched, now, false)
	return ok, reason, nil
}

// writeGitHubOutput appends "should_release=true|false" to path for GitHub
// Actions step outputs. An empty path is a no-op.
func writeGitHubOutput(path string, ok bool) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	val := "false"
	if ok {
		val = "true"
	}
	_, err = fmt.Fprintf(f, "should_release=%s\n", val)
	return err
}

func envOr(primary, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(primary)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(fallback))
}

func main() {
	repo := envOr("REPO", "GITHUB_REPOSITORY")
	token := envOr("GH_TOKEN", "GITHUB_TOKEN")
	apiBase := strings.TrimSpace(os.Getenv("GITHUB_API_URL"))
	if apiBase == "" {
		apiBase = defaultAPIBase
	}
	workflowFile := strings.TrimSpace(os.Getenv("WORKFLOW_FILE"))
	if workflowFile == "" {
		workflowFile = defaultWorkflowFile
	}
	force := strings.EqualFold(strings.TrimSpace(os.Getenv("FORCE")), "true")

	var currentRunID int64
	if rawID := envOr("RUN_ID", "GITHUB_RUN_ID"); rawID != "" {
		parsed, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gate error: invalid run ID %q: %v\n", rawID, err)
			os.Exit(1)
		}
		currentRunID = parsed
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := &http.Client{Timeout: httpTimeout}
	ok, reason, err := evaluateGate(ctx, client, apiBase, token, repo, workflowFile, currentRunID, force, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(os.Stderr, "gate error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("gate: should_release=%t (%s)\n", ok, reason)
	if err := writeGitHubOutput(os.Getenv("GITHUB_OUTPUT"), ok); err != nil {
		fmt.Fprintf(os.Stderr, "gate error: write GITHUB_OUTPUT: %v\n", err)
		os.Exit(1)
	}
}
