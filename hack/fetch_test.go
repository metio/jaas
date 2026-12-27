/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

// Package hack_test runs the shell helpers of this directory against local
// servers.
package hack_test

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fetchResult struct {
	exitCode int
	requests int
	body     string
	stderr   string
	took     time.Duration
}

// runFetch serves the answers in order, repeating the last one, and runs fetch
// from fetch.sh against them. The settings are shell assignments that override
// the limits fetch.sh declares; pauses are off unless a case sets one.
func runFetch(t *testing.T, settings string, answers ...http.HandlerFunc) fetchResult {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(requests.Add(1))
		answers[min(n, len(answers))-1](w, r)
	}))
	t.Cleanup(server.Close)
	got := runFetchURL(t, settings, server.URL+"/file")
	got.requests = int(requests.Load())
	return got
}

func runFetchURL(t *testing.T, settings, url string) fetchResult {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, "out")
	script := "set -euo pipefail\nsource ./fetch.sh\nfetch_pause=0\n" + settings + "\nfetch \"$1\" \"$2\"\n"
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script, "bash", url, file)
	// An empty HOME and no_proxy keep the developer's curl configuration out.
	cmd.Env = append(os.Environ(), "HOME="+dir, "CURL_HOME="+dir, "no_proxy=*")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	got := fetchResult{stderr: stderr.String(), took: time.Since(start)}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		got.exitCode = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("running fetch: %v", err)
	}
	if content, err := os.ReadFile(file); err == nil {
		got.body = string(content)
	}
	return got
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func body(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(text)) }
}

// reset closes the connection with a TCP RST before any answer.
func reset(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(err)
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

// truncated announces more bytes than it sends.
func truncated(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = w.Write([]byte("a partial body that must not survive"))
}

// stalled holds the request until the client gives up.
func stalled(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func TestFetch_RetriesAnOutage(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		settings string
		failure  http.HandlerFunc
	}{
		"500":              {failure: status(http.StatusInternalServerError)},
		"501":              {failure: status(http.StatusNotImplemented)},
		"503":              {failure: status(http.StatusServiceUnavailable)},
		"429":              {failure: status(http.StatusTooManyRequests)},
		"reset connection": {failure: reset},
		"truncated body":   {failure: truncated},
		"stalled answer":   {failure: stalled, settings: "fetch_request_limit=1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := runFetch(t, tc.settings, tc.failure, body("ok"))
			if got.exitCode != 0 || got.body != "ok" || got.requests != 2 {
				t.Errorf("exit %d, body %q after %d requests, want exit 0 and \"ok\" after 2\n%s",
					got.exitCode, got.body, got.requests, got.stderr)
			}
		})
	}
}

func TestFetch_FailsWithCurlsErrorOnceTheAttemptsAreUsedUp(t *testing.T) {
	t.Parallel()
	got := runFetch(t, "", status(http.StatusServiceUnavailable))
	if got.exitCode != 22 || got.requests != 5 {
		t.Errorf("exit %d after %d requests, want curl's 22 after 5", got.exitCode, got.requests)
	}
	lines := strings.Split(strings.TrimSpace(got.stderr), "\n")
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "curl: (22)") || !strings.Contains(last, "503") {
		t.Errorf("last line on stderr is %q, want curl's 503 error", last)
	}
}

func TestFetch_AsksOnceForAnErrorARetryCannotRepair(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			got := runFetch(t, "", status(code), body("ok"))
			if got.exitCode != 22 || got.requests != 1 {
				t.Errorf("exit %d after %d requests, want 22 after 1\n%s", got.exitCode, got.requests, got.stderr)
			}
		})
	}
}

func TestFetch_RetriesARefusedConnection(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + listener.Addr().String() + "/file"
	_ = listener.Close()
	got := runFetchURL(t, "", url)
	if retries := strings.Count(got.stderr, "retrying "); got.exitCode != 7 || retries != 4 {
		t.Errorf("exit %d after %d retries, want curl's 7 after 4\n%s", got.exitCode, retries, got.stderr)
	}
}

func TestFetch_StopsAtTheTotalLimit(t *testing.T) {
	t.Parallel()
	t.Run("before a pause that would pass it", func(t *testing.T) {
		t.Parallel()
		got := runFetch(t, "fetch_pause=30\nfetch_total_limit=10", status(http.StatusTooManyRequests))
		if got.exitCode != 22 || got.requests != 1 || got.took > 10*time.Second {
			t.Errorf("exit %d after %d requests in %s, want 22 after 1 without the pause", got.exitCode, got.requests, got.took)
		}
	})
	t.Run("during a stalled answer", func(t *testing.T) {
		t.Parallel()
		got := runFetch(t, "fetch_total_limit=2", stalled)
		if got.exitCode != 28 || got.took > 10*time.Second {
			t.Errorf("exit %d in %s, want curl's 28 within the limit", got.exitCode, got.took)
		}
	})
}
