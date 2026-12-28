/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/metio/jaas/internal/handler"
	"github.com/metio/jaas/internal/mcp"
	"github.com/metio/jaas/internal/operator"
	"github.com/metio/jaas/internal/storage"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/client-go/rest"
)

// The shutdown await window must outlast the manager's own graceful-shutdown
// window, or a correct-but-slow drain races the deadline and reports a clean
// shutdown as a hang (exit code 1).
func TestOperatorAwaitTimeoutExceedsManagerGraceful(t *testing.T) {
	if operatorAwaitTimeout <= operator.GracefulShutdownTimeout {
		t.Errorf("operatorAwaitTimeout (%s) must exceed operator.GracefulShutdownTimeout (%s)",
			operatorAwaitTimeout, operator.GracefulShutdownTimeout)
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func TestResolveCommit(t *testing.T) {
	bi := func(settings ...debug.BuildSetting) *debug.BuildInfo {
		return &debug.BuildInfo{Settings: settings}
	}

	tests := []struct {
		name   string
		linker string
		info   *debug.BuildInfo
		ok     bool
		want   string
	}{
		{
			name:   "linker value wins over buildinfo",
			linker: "abc123",
			info: bi(
				debug.BuildSetting{Key: "vcs.revision", Value: "from-buildinfo"},
				debug.BuildSetting{Key: "vcs.modified", Value: "true"},
			),
			ok:   true,
			want: "abc123",
		},
		{
			name:   "linker empty string is respected as override",
			linker: "",
			info:   nil,
			ok:     false,
			want:   "",
		},
		{
			name:   "sentinel with trailing space is NOT sentinel",
			linker: commitSentinel + " ",
			info:   bi(debug.BuildSetting{Key: "vcs.revision", Value: "x"}),
			ok:     true,
			want:   commitSentinel + " ",
		},
		{
			name:   "sentinel + no buildinfo → sentinel",
			linker: commitSentinel,
			info:   nil,
			ok:     false,
			want:   commitSentinel,
		},
		{
			name:   "sentinel + non-nil info but ok=false → sentinel",
			linker: commitSentinel,
			info:   bi(),
			ok:     false,
			want:   commitSentinel,
		},
		{
			name:   "sentinel + empty buildinfo → sentinel",
			linker: commitSentinel,
			info:   bi(),
			ok:     true,
			want:   commitSentinel,
		},
		{
			name:   "sentinel + buildinfo without vcs.revision → sentinel",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "GOOS", Value: "linux"},
				debug.BuildSetting{Key: "vcs.modified", Value: "true"},
			),
			ok:   true,
			want: commitSentinel,
		},
		{
			name:   "sentinel + empty vcs.revision → sentinel",
			linker: commitSentinel,
			info:   bi(debug.BuildSetting{Key: "vcs.revision", Value: ""}),
			ok:     true,
			want:   commitSentinel,
		},
		{
			name:   "sentinel + revision only (no modified field) → revision",
			linker: commitSentinel,
			info:   bi(debug.BuildSetting{Key: "vcs.revision", Value: "halfinfo"}),
			ok:     true,
			want:   "halfinfo",
		},
		{
			name:   "sentinel + revision + modified=false → revision",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "vcs.revision", Value: "deadbeef"},
				debug.BuildSetting{Key: "vcs.modified", Value: "false"},
			),
			ok:   true,
			want: "deadbeef",
		},
		{
			name:   "sentinel + revision + modified=true → revision-dirty",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "vcs.revision", Value: "deadbeef"},
				debug.BuildSetting{Key: "vcs.modified", Value: "true"},
			),
			ok:   true,
			want: "deadbeef-dirty",
		},
		{
			name:   "sentinel + revision + modified=garbage → not dirty",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "vcs.revision", Value: "deadbeef"},
				debug.BuildSetting{Key: "vcs.modified", Value: "maybe"},
			),
			ok:   true,
			want: "deadbeef",
		},
		{
			name:   "sentinel + revision + modified=empty → not dirty",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "vcs.revision", Value: "deadbeef"},
				debug.BuildSetting{Key: "vcs.modified", Value: ""},
			),
			ok:   true,
			want: "deadbeef",
		},
		{
			name:   "sentinel + full 40-char SHA preserved",
			linker: commitSentinel,
			info: bi(debug.BuildSetting{
				Key:   "vcs.revision",
				Value: "1234567890abcdef1234567890abcdef12345678",
			}),
			ok:   true,
			want: "1234567890abcdef1234567890abcdef12345678",
		},
		{
			name:   "sentinel + irrelevant settings around revision",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "GOOS", Value: "linux"},
				debug.BuildSetting{Key: "GOARCH", Value: "amd64"},
				debug.BuildSetting{Key: "vcs", Value: "git"},
				debug.BuildSetting{Key: "vcs.revision", Value: "abc123"},
				debug.BuildSetting{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
				debug.BuildSetting{Key: "vcs.modified", Value: "false"},
			),
			ok:   true,
			want: "abc123",
		},
		{
			name:   "duplicate vcs.revision settings: last wins",
			linker: commitSentinel,
			info: bi(
				debug.BuildSetting{Key: "vcs.revision", Value: "first"},
				debug.BuildSetting{Key: "vcs.revision", Value: "second"},
			),
			ok:   true,
			want: "second",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveCommit(tc.linker, tc.info, tc.ok)
			if got != tc.want {
				t.Errorf("resolveCommit(%q, ...) = %q, want %q", tc.linker, got, tc.want)
			}
		})
	}
}

func TestDrainBeforeShutdown_FlipsReadyToFalse(t *testing.T) {
	state := handler.NewHealthState()
	state.SetReady(true)
	drainBeforeShutdown(make(chan os.Signal), state, 0, discardLogger())
	if state.Ready() {
		t.Error("Ready() = true after drain; want false")
	}
}

func TestDrainBeforeShutdown_FlipsReadyEvenWhenAlreadyFalse(t *testing.T) {
	state := handler.NewHealthState()
	// Never marked ready in the first place.
	drainBeforeShutdown(make(chan os.Signal), state, 0, discardLogger())
	if state.Ready() {
		t.Error("Ready() = true after drain on never-ready state")
	}
}

func TestDrainBeforeShutdown_DoesNotTouchStarted(t *testing.T) {
	state := handler.NewHealthState()
	state.MarkStarted()
	state.SetReady(true)
	drainBeforeShutdown(make(chan os.Signal), state, 0, discardLogger())
	if !state.Started() {
		t.Error("Started() flipped to false; drain must not touch the started flag")
	}
}

func TestDrainBeforeShutdown_ZeroDelayReturnsImmediately(t *testing.T) {
	state := handler.NewHealthState()
	start := time.Now()
	drainBeforeShutdown(make(chan os.Signal), state, 0, discardLogger())
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Errorf("took %v with delay=0; want < 50ms", elapsed)
	}
}

func TestDrainBeforeShutdown_NegativeDelayReturnsImmediately(t *testing.T) {
	state := handler.NewHealthState()
	start := time.Now()
	drainBeforeShutdown(make(chan os.Signal), state, -1*time.Second, discardLogger())
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Errorf("took %v with negative delay; want < 50ms", elapsed)
	}
}

func TestDrainBeforeShutdown_PositiveDelaySleepsAtLeastThatLong(t *testing.T) {
	state := handler.NewHealthState()
	delay := 60 * time.Millisecond
	start := time.Now()
	drainBeforeShutdown(make(chan os.Signal), state, delay, discardLogger())
	if elapsed := time.Since(start); elapsed < delay {
		t.Errorf("took %v; want at least %v", elapsed, delay)
	}
}

func TestDrainBeforeShutdown_FlipsReadyBeforeSleeping(t *testing.T) {
	// Concurrent reader observes Ready()==false while drainBeforeShutdown is
	// still sleeping — proves the flip happens before the sleep, not after.
	state := handler.NewHealthState()
	state.SetReady(true)

	delay := 200 * time.Millisecond
	done := make(chan struct{})
	var observedReady bool
	var mu sync.Mutex

	go func() {
		// Wait until well into the sleep, then sample Ready().
		time.Sleep(delay / 4)
		mu.Lock()
		observedReady = state.Ready()
		mu.Unlock()
		close(done)
	}()

	drainBeforeShutdown(make(chan os.Signal), state, delay, discardLogger())
	<-done

	mu.Lock()
	defer mu.Unlock()
	if observedReady {
		t.Error("observed Ready()==true mid-sleep; flip must happen before the sleep")
	}
}

func TestDrainBeforeShutdown_LogsAtInfoLevelWhenDelaying(t *testing.T) {
	state := handler.NewHealthState()

	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	drainBeforeShutdown(make(chan os.Signal), state, 30*time.Millisecond, logger)

	output := buf.String()
	if !strings.Contains(output, "level=INFO") {
		t.Errorf("expected an INFO record; got %q", output)
	}
	if !strings.Contains(output, "Draining") {
		t.Errorf("expected message about draining; got %q", output)
	}
	if !strings.Contains(output, "delay=30ms") {
		t.Errorf("expected delay attribute; got %q", output)
	}
}

func TestDrainBeforeShutdown_DoesNotLogWhenDelayIsZero(t *testing.T) {
	state := handler.NewHealthState()

	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	drainBeforeShutdown(make(chan os.Signal), state, 0, logger)

	if buf.Len() != 0 {
		t.Errorf("expected no log output with delay=0; got %q", buf.String())
	}
}

func TestCommitPackageVariable_IsResolvedAtInit(t *testing.T) {
	// After init() the commit var must not be empty, and (when buildinfo gave
	// us a real revision) it must have a plausible shape. The dev container
	// mounts the repo so buildinfo's vcs settings are populated.
	if commit == "" {
		t.Fatal("commit is empty; init() failed to resolve")
	}
	if commit == commitSentinel {
		t.Skip("buildinfo lacks vcs.revision in this environment; nothing to assert beyond non-empty")
	}
	trimmed := strings.TrimSuffix(commit, "-dirty")
	if len(trimmed) < 7 {
		t.Errorf("commit = %q; trimmed revision %q looks too short to be a real SHA", commit, trimmed)
	}
}

// ---- pflag CLI convention --------------------------------------------------

// The CLI is POSIX double-dash (github.com/spf13/pflag): a single-dash long
// flag is not a long flag at all, so it must fail parse with the exit-2
// flag-error code rather than be silently accepted. This pins the convention
// against an accidental swap back to the standard-library flag package, which
// would accept both -flag and --flag.
func TestRun_SingleDashLongFlagFailsParse(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{"-port", "9999"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 for single-dash long flag; stderr=%q", code, stderr.String())
	}
}

// The double-dash form of the same flag parses; the snippet directory is
// observable over the jsonnet endpoint, proving the value reached the handler.
func TestRun_DoubleDashLongFlagParses(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok", "main.jsonnet"), []byte(`{ ok: true }`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t, []string{"--snippet-directory", dir}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/ok")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 with --snippet-directory", resp.StatusCode)
	}
}

// Repeatable flags use pflag StringArray, which appends one value per flag
// occurrence and must NOT comma-split — a single --ext-var carrying a comma
// (or a path containing one) stays a single value. This asserts each
// occurrence appends rather than overwrites, and that a comma in the value
// is preserved verbatim.
func TestRun_ExtVarFlag_RepeatableAndNotCommaSplit(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "show"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "show", "main.jsonnet"),
		[]byte(`{ a: std.extVar("a"), b: std.extVar("b") }`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t, []string{
		"--snippet-directory=" + dir,
		"--ext-var=a=one",
		"--ext-var=b=x,y", // comma must survive — StringArray, not StringSlice
	}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/show")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"one"`) {
		t.Errorf("body = %q, want first --ext-var value 'one'", string(body))
	}
	if !strings.Contains(string(body), `"x,y"`) {
		t.Errorf("body = %q, want comma preserved verbatim ('x,y'); StringArray must not comma-split", string(body))
	}
}

// The webhook server is wired only inside the operator boot path, so
// --enable-webhook without --enable-flux-integration would silently boot an
// HTTP-only evaluator with no admission validation. run rejects that combo as
// a flag error (exit 2) rather than booting a security-relevant no-op. This is
// a pure flag-level check that needs no apiserver.
func TestRun_EnableWebhookWithoutFluxIntegrationFailsWithExit2(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{"--enable-webhook"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--enable-webhook requires --enable-flux-integration") {
		t.Errorf("stderr = %q, want it to explain the flag dependency", stderr.String())
	}
}

// webhookFlagMisuseArgs is an operator-mode command line whose kubeconfig does
// not exist: a run that gets as far as loading it exits 1, so exit 2 proves the
// flag check came first.
func webhookFlagMisuseArgs(t *testing.T, extra ...string) []string {
	t.Helper()
	return append([]string{
		"--enable-flux-integration",
		"--enable-webhook",
		"--webhook-cert-mode=self-signed",
		"--kubeconfig=" + filepath.Join(t.TempDir(), "missing"),
		"--storage-path=" + t.TempDir(),
		"--storage-base-url=http://example.test/a",
		"--metrics-bind-address=0",
	}, extra...)
}

func TestRun_SelfSignedWithoutVWCName_ExitsTwoBeforeKubeconfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run(webhookFlagMisuseArgs(t), nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stderr.String(), "--webhook-validating-config-name") {
		t.Errorf("stderr = %q, want it to name --webhook-validating-config-name", stderr.String())
	}
}

func TestRun_ShortWebhookCertValidity_ExitsTwoBeforeKubeconfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run(webhookFlagMisuseArgs(t,
		"--webhook-validating-config-name=v",
		"--webhook-cert-validity=30s",
	), nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stderr.String(), "--webhook-cert-validity") {
		t.Errorf("stderr = %q, want it to name --webhook-cert-validity", stderr.String())
	}
}

func withRestoredSlogDefault(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// ---- run: helpers ----------------------------------------------------------

// freePort opens an ephemeral listener, captures its address, and closes it.
// There is an inherent race between releasing the port and the next caller
// re-binding it; in practice this is reliable enough for tests on a single
// machine and is the standard "find a free port" pattern.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if err := l.Close(); err != nil {
		t.Fatalf("freePort close: %v", err)
	}
	return port
}

// waitForReady polls an /live endpoint until it responds 200 or the deadline
// hits, so tests don't have to time.Sleep for indeterminate startup windows.
func waitForReady(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/live")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become live within %v", addr, timeout)
}

// runInBackground starts run() in a goroutine and returns a way to drive its
// shutdown and recover its exit code. Tests should defer cleanup to make sure
// the goroutine doesn't leak if assertions fail.
type runHandle struct {
	t       *testing.T
	stdout  *bytes.Buffer
	stderr  *bytes.Buffer
	sigs    chan os.Signal
	done    chan int
	jsonnet string // host:port
	mgmt    string // host:port
}

func runInBackground(t *testing.T, extraArgs []string, env []string) *runHandle {
	t.Helper()
	jsonnetPort := freePort(t)
	mgmtPort := freePort(t)

	h := &runHandle{
		t:       t,
		stdout:  &bytes.Buffer{},
		stderr:  &bytes.Buffer{},
		sigs:    make(chan os.Signal, 1),
		done:    make(chan int, 1),
		jsonnet: "127.0.0.1:" + jsonnetPort,
		mgmt:    "127.0.0.1:" + mgmtPort,
	}

	args := append([]string{
		"--listen-address=127.0.0.1",
		"--port=" + jsonnetPort,
		"--management-listen-address=127.0.0.1",
		"--management-port=" + mgmtPort,
		"--shutdown-delay=0",
	}, extraArgs...)

	withRestoredSlogDefault(t)

	go func() {
		h.done <- run(args, env, h.stdout, h.stderr, h.sigs)
	}()

	waitForReady(t, h.mgmt, 30*time.Second)
	return h
}

func (h *runHandle) shutdown(t *testing.T, want int) {
	t.Helper()
	h.sigs <- syscall.SIGTERM
	select {
	case got := <-h.done:
		if got != want {
			t.Errorf("exit code = %d, want %d; stdout=%s; stderr=%s",
				got, want, h.stdout.String(), h.stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("run did not return within 10s")
	}
}

// ---- run: behavior --------------------------------------------------------

// TestRun_DualStackBindAddressBoots proves the chart-default `::`
// (IPv6 wildcard, with IPV6_V6ONLY=0 it accepts IPv4 too on Linux)
// listen address gets through net.JoinHostPort without an
// "address X: too many colons" stumble, and the resulting listener
// accepts a connection from 127.0.0.1.
func TestOCILibraryAliasesFromPaths(t *testing.T) {
	// Two paths, each with two subdirs. One overlapping name.
	dirA := t.TempDir()
	dirB := t.TempDir()
	for _, sub := range []string{"grafonnet", "docsonnet"} {
		if err := os.Mkdir(filepath.Join(dirA, sub), 0o755); err != nil {
			t.Fatalf("mkdir A/%s: %v", sub, err)
		}
	}
	for _, sub := range []string{"xtd", "grafonnet"} { // grafonnet duplicates dirA's
		if err := os.Mkdir(filepath.Join(dirB, sub), 0o755); err != nil {
			t.Fatalf("mkdir B/%s: %v", sub, err)
		}
	}
	// Drop a non-dir entry under dirA — must be filtered.
	if err := os.WriteFile(filepath.Join(dirA, "junk.txt"), []byte("ignore me"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ociLibraryAliasesFromPaths([]string{dirA, dirB})

	// Order matches walk order — assert membership + dedup.
	want := map[string]bool{"grafonnet": true, "docsonnet": true, "xtd": true}
	if len(got) != len(want) {
		t.Errorf("got %v (len %d), want %d unique aliases", got, len(got), len(want))
	}
	seen := map[string]int{}
	for _, name := range got {
		seen[name]++
	}
	for k := range want {
		if seen[k] != 1 {
			t.Errorf("alias %q appeared %d times, want 1", k, seen[k])
		}
	}
	if _, present := seen["junk.txt"]; present {
		t.Error("junk.txt was incorrectly classified as an alias (filter dropped non-dirs)")
	}
}

func TestOCILibraryAliasesFromPaths_MissingDirSkippedSilently(t *testing.T) {
	got := ociLibraryAliasesFromPaths([]string{"/this/does/not/exist", t.TempDir()})
	if len(got) != 0 {
		t.Errorf("got %v, want empty slice (no readable subdirs)", got)
	}
}

func TestOCILibraryAliasesFromPaths_EmptyInput(t *testing.T) {
	got := ociLibraryAliasesFromPaths(nil)
	if len(got) != 0 {
		t.Errorf("got %v, want empty", got)
	}
}

func TestOCILibrariesFromPaths_LoadsFileContents(t *testing.T) {
	dir := t.TempDir()
	libDir := filepath.Join(dir, "grafonnet")
	if err := os.MkdirAll(filepath.Join(libDir, "panels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "main.libsonnet"), []byte(`{ root: true }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "panels", "graph.libsonnet"), []byte(`{ kind: "graph" }`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-importable extension: must be skipped.
	if err := os.WriteFile(filepath.Join(libDir, "README.md"), []byte(`# grafonnet`), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ociLibrariesFromPaths([]string{dir})
	lib, ok := got["grafonnet"]
	if !ok {
		t.Fatalf("grafonnet alias missing; got %v", got)
	}
	if lib.Files["main.libsonnet"] != `{ root: true }` {
		t.Errorf("main.libsonnet = %q", lib.Files["main.libsonnet"])
	}
	if lib.Files["panels/graph.libsonnet"] != `{ kind: "graph" }` {
		t.Errorf("panels/graph.libsonnet = %q", lib.Files["panels/graph.libsonnet"])
	}
	if _, surfaced := lib.Files["README.md"]; surfaced {
		t.Error("README.md unexpectedly included; non-jsonnet files must be filtered")
	}
}

// A duplicate alias across --library-path entries resolves to the RIGHTMOST
// entry — matching the flag's documented "rightmost matching library will be
// used" and go-jsonnet's FileImporter (which iterates JPaths in reverse), so
// the operator render path agrees with the HTTP and MCP paths.
func TestOCILibrariesFromPaths_RightmostWinsOnDuplicateAlias(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirA, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dirB, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "shared", "main.libsonnet"), []byte(`{ from: "A" }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "shared", "main.libsonnet"), []byte(`{ from: "B" }`), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ociLibrariesFromPaths([]string{dirA, dirB})
	lib := got["shared"]
	if lib.Files["main.libsonnet"] != `{ from: "B" }` {
		t.Errorf("got %q, want rightmost-wins from dirB (the last --library-path)", lib.Files["main.libsonnet"])
	}
}

func TestOCILibrariesFromPaths_MissingDirsAreSkipped(t *testing.T) {
	got := ociLibrariesFromPaths([]string{"/does/not/exist"})
	if len(got) != 0 {
		t.Errorf("got %v, want empty", got)
	}
}

// A jsonnet-bundler vendor tree carries legacy alias links such as
// `grafonnet -> github.com/grafana/grafonnet/gen/grafonnet-latest`. go-jsonnet's
// FileImporter follows them on the HTTP and stdio paths, so the operator's scan
// must load the linked directory under the link's name and know it as an alias.
func TestOCILibrariesFromPaths_FollowsInRootSymlinkedAliasDir(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "github.com", "x", "lib")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "main.libsonnet"), []byte(`{ linked: true }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("github.com", "x", "lib"), filepath.Join(root, "grafonnet")); err != nil {
		t.Fatal(err)
	}

	got := ociLibrariesFromPaths([]string{root})
	lib, ok := got["grafonnet"]
	if !ok {
		t.Fatalf("symlinked alias grafonnet missing; got %v", got)
	}
	if lib.Files["main.libsonnet"] != `{ linked: true }` {
		t.Errorf("grafonnet/main.libsonnet = %q, want the link target's content", lib.Files["main.libsonnet"])
	}
	if !slices.Contains(ociLibraryAliasesFromPaths([]string{root}), "grafonnet") {
		t.Error("symlinked alias grafonnet missing from the known alias set")
	}
}

// A file link inside a library may point anywhere within the --library-path
// root, which is how vendor trees share files between packages.
func TestOCILibrariesFromPaths_FollowsInRootSymlinkedFile(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared", "util.libsonnet"), []byte(`{ util: true }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "shared", "util.libsonnet"), filepath.Join(root, "lib", "util.libsonnet")); err != nil {
		t.Fatal(err)
	}

	got := ociLibrariesFromPaths([]string{root})
	if got["lib"].Files["util.libsonnet"] != `{ util: true }` {
		t.Errorf("lib/util.libsonnet = %q, want the in-root link target's content", got["lib"].Files["util.libsonnet"])
	}
}

// Every tenant snippet can import an OCI library, so the scan must never read a
// file outside --library-path: a link to the operator's service-account token
// or a mounted secret would otherwise land in every tenant's importer.
func TestOCILibrariesFromPaths_RefusesSymlinksEscapingLibraryPath(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "token")
	if err := os.WriteFile(secret, []byte(`operator-token`), 0o644); err != nil {
		t.Fatal(err)
	}
	secretDir := filepath.Join(outside, "serviceaccount")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "token.json"), []byte(`"operator-token"`), 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	lib := filepath.Join(root, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "main.libsonnet"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(lib, "leak.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", filepath.Base(outside), "token"), filepath.Join(lib, "relative-leak.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretDir, filepath.Join(root, "sa")); err != nil {
		t.Fatal(err)
	}

	got := ociLibrariesFromPaths([]string{root})
	for _, name := range []string{"leak.json", "relative-leak.json"} {
		if body, ok := got["lib"].Files[name]; ok {
			t.Errorf("lib/%s read a file outside --library-path: %q", name, body)
		}
	}
	if _, ok := got["lib"].Files["main.libsonnet"]; !ok {
		t.Error("lib/main.libsonnet must still load next to the refused links")
	}
	if l, ok := got["sa"]; ok {
		t.Errorf("alias sa links outside --library-path and must not load; got %v", l.Files)
	}
	if slices.Contains(ociLibraryAliasesFromPaths([]string{root}), "sa") {
		t.Error("alias sa links outside --library-path and must not be a known alias")
	}
}

func TestLoadOCILibraries_LoadsReadableAndSkipsEmpty(t *testing.T) {
	// One path holds a usable library; the other is an empty directory with
	// a content-free subdir. loadOCILibraries must fold in the usable one
	// and warn-and-continue past the empty subdir without failing.
	good := t.TempDir()
	libDir := filepath.Join(good, "examplonet")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "main.libsonnet"), []byte(`{ ok: true }`), 0o644); err != nil {
		t.Fatal(err)
	}

	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, "nothing"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := loadOCILibraries(context.Background(), []string{good, empty})
	if _, ok := got["examplonet"]; !ok {
		t.Fatalf("examplonet missing; got %v", got)
	}
	if _, ok := got["nothing"]; ok {
		t.Error("empty library directory must not surface an alias")
	}
	if len(got) != 1 {
		t.Errorf("loaded %d libraries, want exactly 1", len(got))
	}
}

func TestLoadOCILibraries_EmptyResultIsEmptyMap(t *testing.T) {
	got := loadOCILibraries(context.Background(), nil)
	if len(got) != 0 {
		t.Errorf("got %v, want empty", got)
	}
}

func TestResolveSelfSignedNamespace(t *testing.T) {
	saDir := t.TempDir()
	saFile := filepath.Join(saDir, "namespace")
	if err := os.WriteFile(saFile, []byte("  sa-file-ns\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingFile := filepath.Join(t.TempDir(), "nope")

	tests := []struct {
		name        string
		svcNs, leNs string
		env         []string
		saPath      string
		want        string
	}{
		{name: "explicit service namespace wins", svcNs: "svc", leNs: "le", env: []string{"POD_NAMESPACE=pod"}, saPath: saFile, want: "svc"},
		{name: "leader-election namespace next", leNs: "le", env: []string{"POD_NAMESPACE=pod"}, saPath: saFile, want: "le"},
		{name: "POD_NAMESPACE downward-API env", env: []string{"OTHER=x", "POD_NAMESPACE=pod"}, saPath: saFile, want: "pod"},
		{name: "service-account namespace file fallback", saPath: saFile, want: "sa-file-ns"},
		{name: "all empty yields empty", saPath: missingFile, want: ""},
		{name: "blank POD_NAMESPACE falls through to file", env: []string{"POD_NAMESPACE="}, saPath: saFile, want: "sa-file-ns"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orig := serviceAccountNamespaceFile
			serviceAccountNamespaceFile = tc.saPath
			defer func() { serviceAccountNamespaceFile = orig }()
			if got := resolveSelfSignedNamespace(tc.svcNs, tc.leNs, tc.env); got != tc.want {
				t.Errorf("resolveSelfSignedNamespace = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProvisionSelfSignedWebhookCert_EmptyNamespaceErrors(t *testing.T) {
	_, err := provisionSelfSignedWebhookCert(context.Background(), &rest.Config{}, selfsignedConfig{
		Namespace: "",
		CertDir:   t.TempDir(),
	})
	if err == nil {
		t.Fatal("expected error for empty namespace, got nil")
	}
	if !strings.Contains(err.Error(), "namespace is required") {
		t.Errorf("error = %v, want it to mention the missing namespace", err)
	}
}

func TestProvisionSelfSignedWebhookCert_UnwritableCertDirErrors(t *testing.T) {
	// CertDir is rooted under a regular file, so MkdirAll cannot create it.
	parent := t.TempDir()
	notADir := filepath.Join(parent, "regular-file")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := provisionSelfSignedWebhookCert(context.Background(), &rest.Config{}, selfsignedConfig{
		Namespace: "jaas-system",
		CertDir:   filepath.Join(notADir, "certs"),
	})
	if err == nil {
		t.Fatal("expected error for unwritable cert dir, got nil")
	}
	if !strings.Contains(err.Error(), "mkdir cert dir") {
		t.Errorf("error = %v, want mkdir cert dir failure", err)
	}
}

func TestRun_DualStackBindAddressBoots(t *testing.T) {
	jsonnetPort := freePort(t)
	mgmtPort := freePort(t)

	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	done := make(chan int, 1)
	withRestoredSlogDefault(t)
	go func() {
		done <- run([]string{
			"--listen-address=::",
			"--port=" + jsonnetPort,
			"--management-listen-address=::",
			"--management-port=" + mgmtPort,
			"--shutdown-delay=0",
		}, nil, &stdout, &stderr, sigs)
	}()

	// /live must be reachable over IPv4 — proves the dual-stack
	// socket accepts v4-mapped connections.
	waitForReady(t, "127.0.0.1:"+mgmtPort, 30*time.Second)

	sigs <- syscall.SIGTERM
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code = %d, want 0; stdout=%s stderr=%s",
				code, stdout.String(), stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return within 10s")
	}
}

func TestRun_VersionFlagPrintsAndExits(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--version"}, nil, &stdout, &stderr, sigs)

	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	out := stdout.String()
	if !strings.HasPrefix(out, "version: ") {
		t.Errorf("stdout = %q, want it to start with 'version: '", out)
	}
	if !strings.Contains(out, "commit:") {
		t.Errorf("stdout = %q, want it to contain 'commit:'", out)
	}
}

func TestRun_VersionFlagBeforeOtherFlagsStillWorks(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--version", "--port=9999"}, nil, &stdout, &stderr, sigs)
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

func TestRun_HelpFlagReturnsZero(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--help"}, nil, &stdout, &stderr, sigs)
	if code != 0 {
		t.Errorf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
}

func TestRun_HelpFlagWritesUsageToStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	_ = run([]string{"--help"}, nil, &stdout, &stderr, sigs)
	// pflag's usage output lists flags in their POSIX double-dash form, e.g. "--port".
	if !strings.Contains(stderr.String(), "--port") {
		t.Errorf("stderr = %q, want usage output", stderr.String())
	}
}

func TestRun_UnknownFlagReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--this-flag-does-not-exist"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
}

func TestParseWatchNamespaces(t *testing.T) {
	cases := []struct {
		name string
		flag string
		env  []string
		want []string
	}{
		{"empty is cluster-wide (nil)", "", nil, nil},
		{"comma list", "a,b,c", nil, []string{"a", "b", "c"}},
		{"trims and drops empties", " a , ,b, ", nil, []string{"a", "b"}},
		{"env fallback when flag empty", "", []string{"FOO=x", "JAAS_WATCH_NAMESPACES=team-a,team-b"}, []string{"team-a", "team-b"}},
		{"flag wins over env", "only", []string{"JAAS_WATCH_NAMESPACES=ignored"}, []string{"only"}},
		{"blank flag and blank env is nil", "   ", []string{"JAAS_WATCH_NAMESPACES="}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseWatchNamespaces(tc.flag, tc.env)
			if !slices.Equal(got, tc.want) {
				t.Errorf("parseWatchNamespaces(%q, %v) = %v, want %v", tc.flag, tc.env, got, tc.want)
			}
		})
	}
}

func TestAwaitGoroutines_TimesOutOnUnclosedChannel(t *testing.T) {
	never := make(chan struct{})
	if awaitGoroutines(context.Background(), 10*time.Millisecond, map[string]<-chan struct{}{"stuck": never}) {
		t.Error("awaitGoroutines returned true while a channel never closes")
	}
}

func TestAwaitGoroutines_ClosedAndNilChannelsBothOK(t *testing.T) {
	done := make(chan struct{})
	close(done)
	ok := awaitGoroutines(context.Background(), time.Second, map[string]<-chan struct{}{
		"closed":  done,
		"skipped": nil, // a goroutine that never started → skipped
	})
	if !ok {
		t.Error("awaitGoroutines returned false; a closed channel and a nil (skipped) one should both pass")
	}
}

// fakeSweepBackend satisfies storage.Backend (via the embedded nil
// interface) but only implements Sweep, which is all runStorageSweep calls.
type fakeSweepBackend struct {
	storage.Backend
	calls atomic.Int32
	n     int
	err   error
}

func (f *fakeSweepBackend) Sweep(_ context.Context, _ time.Duration) (int, error) {
	f.calls.Add(1)
	return f.n, f.err
}

func TestRunStorageSweep_SurvivesErrorAndCountsRemovals(t *testing.T) {
	for _, tc := range []struct {
		name string
		be   *fakeSweepBackend
	}{
		{"error path keeps ticking", &fakeSweepBackend{err: errors.New("boom")}},
		{"success path with removals", &fakeSweepBackend{n: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { runStorageSweep(ctx, tc.be, time.Millisecond, time.Minute); close(done) }()
			deadline := time.After(2 * time.Second)
			for tc.be.calls.Load() < 2 {
				select {
				case <-deadline:
					cancel()
					<-done
					t.Fatalf("sweep ran only %d times before timeout", tc.be.calls.Load())
				default:
					time.Sleep(time.Millisecond)
				}
			}
			cancel()
			<-done
		})
	}
}

func TestNewStorageBackend(t *testing.T) {
	t.Run("local missing path", func(t *testing.T) {
		var stderr bytes.Buffer
		b, code := newStorageBackend(context.Background(), &stderr, "local", "", storage.S3Config{})
		if code != 2 || b != nil {
			t.Errorf("got (%v, %d), want (nil, 2) — missing path is flag misuse", b, code)
		}
		if !strings.Contains(stderr.String(), "storage-path") {
			t.Errorf("stderr = %q, want it to name -storage-path", stderr.String())
		}
	})
	t.Run("local ok", func(t *testing.T) {
		var stderr bytes.Buffer
		b, code := newStorageBackend(context.Background(), &stderr, "local", t.TempDir(), storage.S3Config{})
		if code != 0 || b == nil {
			t.Fatalf("got (%v, %d), want a backend and code 0", b, code)
		}
		_ = b.Close()
	})
	t.Run("s3 missing endpoint/bucket", func(t *testing.T) {
		var stderr bytes.Buffer
		if _, code := newStorageBackend(context.Background(), &stderr, "s3", "", storage.S3Config{}); code != 2 {
			t.Errorf("code = %d, want 2 for missing S3 endpoint/bucket (flag misuse)", code)
		}
		if !strings.Contains(stderr.String(), "s3-endpoint") {
			t.Errorf("stderr = %q, want it to name -s3-endpoint", stderr.String())
		}
	})
	t.Run("s3 ok", func(t *testing.T) {
		var stderr bytes.Buffer
		b, code := newStorageBackend(context.Background(), &stderr, "s3", "",
			storage.S3Config{Endpoint: "s3.example.com", Bucket: "b", UseSSL: true})
		if code != 0 || b == nil {
			t.Fatalf("got (%v, %d), want a backend and code 0", b, code)
		}
		_ = b.Close()
	})
	t.Run("unknown backend", func(t *testing.T) {
		var stderr bytes.Buffer
		if _, code := newStorageBackend(context.Background(), &stderr, "bogus", "", storage.S3Config{}); code != 2 {
			t.Errorf("code = %d, want 2 for an unknown backend (flag misuse)", code)
		}
		if !strings.Contains(stderr.String(), "storage-backend") {
			t.Errorf("stderr = %q, want it to name -storage-backend", stderr.String())
		}
	})
}

func TestRun_WebhookWithoutFluxIntegrationReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--enable-webhook"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (webhook requires flux integration)", code)
	}
	if !strings.Contains(stderr.String(), "enable-flux-integration") {
		t.Errorf("stderr = %q, want it to name the missing flag", stderr.String())
	}
}

func TestRun_MalformedDurationFlagReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--write-timeout=not-a-duration"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
}

func TestRun_MalformedIntFlagReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{"--max-stack=not-an-int"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
}

func TestRun_BindFailureOnJsonnetPortReturnsOne(t *testing.T) {
	// Pre-bind the jsonnet port, then ask run to bind the same one.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("preb-bind: %v", err)
	}
	defer blocker.Close()
	blockedPort := strconv.Itoa(blocker.Addr().(*net.TCPAddr).Port)

	mgmtPort := freePort(t)

	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{
		"--listen-address=127.0.0.1",
		"--port=" + blockedPort,
		"--management-listen-address=127.0.0.1",
		"--management-port=" + mgmtPort,
		"--shutdown-delay=0",
	}, nil, &stdout, &stderr, sigs)

	if code != 1 {
		t.Errorf("exit code = %d, want 1; stdout=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "Cannot bind jsonnet listener") {
		t.Errorf("expected jsonnet bind error in logs; got %q", stdout.String())
	}
}

func TestRun_BindFailureOnManagementPortReturnsOne(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pre-bind: %v", err)
	}
	defer blocker.Close()
	blockedPort := strconv.Itoa(blocker.Addr().(*net.TCPAddr).Port)

	jsonnetPort := freePort(t)

	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	code := run([]string{
		"--listen-address=127.0.0.1",
		"--port=" + jsonnetPort,
		"--management-listen-address=127.0.0.1",
		"--management-port=" + blockedPort,
		"--shutdown-delay=0",
	}, nil, &stdout, &stderr, sigs)

	if code != 1 {
		t.Errorf("exit code = %d, want 1; stdout=%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "Cannot bind management listener") {
		t.Errorf("expected management bind error in logs; got %q", stdout.String())
	}
}

func TestRun_GracefulShutdownOnSIGTERM(t *testing.T) {
	h := runInBackground(t, nil, nil)
	h.shutdown(t, 0)
}

func TestRun_GracefulShutdownOnSIGINT(t *testing.T) {
	h := runInBackground(t, nil, nil)
	h.sigs <- syscall.SIGINT
	select {
	case code := <-h.done:
		if code != 0 {
			t.Errorf("exit code = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return on SIGINT")
	}
}

func TestRun_ReadinessFlipsToReadyAfterStartup(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.mgmt + "/ready")
	if err != nil {
		t.Fatalf("GET /ready: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/ready status = %d, want 200 after startup", resp.StatusCode)
	}
}

func TestRun_StartedProbeReturnsOKAfterStartup(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.mgmt + "/start")
	if err != nil {
		t.Fatalf("GET /start: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/start status = %d, want 200 after startup", resp.StatusCode)
	}
}

func TestRun_ServesJsonnetSnippet(t *testing.T) {
	// Wire a snippet directory so we can verify the jsonnet handler is reachable.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hello"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello", "main.jsonnet"), []byte(`{ greeting: "hi" }`), 0o644); err != nil {
		t.Fatal(err)
	}

	h := runInBackground(t, []string{"--snippet-directory=" + dir}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/hello")
	if err != nil {
		t.Fatalf("GET /jsonnet/hello: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"hi"`) {
		t.Errorf("body = %q, want it to contain \"hi\"", string(body))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestRun_LoadsExtVarsFromEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "echo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "echo", "main.jsonnet"),
		[]byte(`{ region: std.extVar("region") }`), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"PATH=/usr/bin",
		"JAAS_EXT_VAR_region=us-east-1",
		"HOME=/home/x",
	}

	h := runInBackground(t, []string{"--snippet-directory=" + dir}, env)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/echo")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"us-east-1"`) {
		t.Errorf("body = %q, want it to contain 'us-east-1'", string(body))
	}
}

func TestRun_DoesNotLoadExtVarsFromActualOSEnviron(t *testing.T) {
	// Sanity check that env is passed through; setting JAAS_EXT_VAR_* in the
	// real process env should have no effect on a run() called with explicit
	// env that doesn't contain it.
	t.Setenv("JAAS_EXT_VAR_should_not_leak", "leaked-into-test")

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "probe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe", "main.jsonnet"),
		// std.extVar("should_not_leak") will fail because we didn't pass it.
		[]byte(`{ ok: true }`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pass a sanitized env without the JAAS_EXT_VAR_ entry.
	h := runInBackground(t, []string{"--snippet-directory=" + dir}, []string{"PATH=/usr/bin"})
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/probe")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "leaked-into-test") {
		t.Errorf("value from os.Environ leaked into run's ExtVars: %q", string(body))
	}
}

func TestRun_LogsStartupBanner(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)
	out := h.stdout.String()
	if !strings.Contains(out, "Starting JaaS") {
		t.Errorf("expected 'Starting JaaS' banner in logs; got %q", out)
	}
	if !strings.Contains(out, `"version":`) {
		t.Errorf("expected version attr in logs; got %q", out)
	}
}

func TestRun_LogsCliFlagsAtInfo(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)
	if !strings.Contains(h.stdout.String(), "CLI flags parsed") {
		t.Errorf("expected 'CLI flags parsed' in logs; got %q", h.stdout.String())
	}
}

func TestRun_LogsShutdownMessage(t *testing.T) {
	h := runInBackground(t, nil, nil)
	h.shutdown(t, 0)
	if !strings.Contains(h.stdout.String(), "JaaS service has shut down") {
		t.Errorf("expected shutdown message in logs; got %q", h.stdout.String())
	}
}

func TestRun_LogsSignalNameOnShutdown(t *testing.T) {
	h := runInBackground(t, nil, nil)
	h.shutdown(t, 0)
	if !strings.Contains(h.stdout.String(), "Received signal") {
		t.Errorf("expected 'Received signal' in logs; got %q", h.stdout.String())
	}
}

func TestRun_LivenessProbeAvailable(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)
	resp, err := http.Get("http://" + h.mgmt + "/live")
	if err != nil {
		t.Fatalf("GET /live: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/live status = %d, want 200", resp.StatusCode)
	}
}

func TestRun_RespectsCustomJsonnetEndpointPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x", "main.jsonnet"), []byte(`{ ok: true }`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t, []string{
		"--snippet-directory=" + dir,
		"--jsonnet-endpoint-path=eval",
	}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/eval/x")
	if err != nil {
		t.Fatalf("GET /eval/x: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 at custom endpoint path", resp.StatusCode)
	}

	// And the default `/jsonnet/` path should NOT be served.
	resp2, err := http.Get("http://" + h.jsonnet + "/jsonnet/x")
	if err != nil {
		t.Fatalf("GET /jsonnet/x: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode == http.StatusOK {
		t.Error("default /jsonnet/ path served even though endpoint was customized")
	}
}

func TestRun_TwoConsecutiveCallsWorkInSameProcess(t *testing.T) {
	// Critical for testability: the refactor must not stash state in the
	// global flag.CommandLine. Two run() calls in sequence should both succeed
	// without "flag redefined" panics from the standard library.
	h1 := runInBackground(t, nil, nil)
	h1.shutdown(t, 0)

	h2 := runInBackground(t, nil, nil)
	h2.shutdown(t, 0)
}

func TestRun_ManagementServerDoesNotExposeJsonnetEndpoint(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x", "main.jsonnet"), []byte(`{ ok: true }`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t, []string{"--snippet-directory=" + dir}, nil)
	defer h.shutdown(t, 0)

	// Jsonnet endpoint on the management port should 404, not serve.
	resp, err := http.Get("http://" + h.mgmt + "/jsonnet/x")
	if err != nil {
		t.Fatalf("GET on management port: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Error("management port served jsonnet endpoint; ports must be isolated")
	}
}

func TestRun_JsonnetServerDoesNotExposeProbes(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)

	// Probes on the jsonnet port should 404, not serve.
	resp, err := http.Get("http://" + h.jsonnet + "/live")
	if err != nil {
		t.Fatalf("GET on jsonnet port: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Error("jsonnet port served /live; ports must be isolated")
	}
}

// ---- JSON error bodies on non-2xx, observed over the wire -----------------

// decodeErrorBody reads & decodes a handler.ProblemDetails from an HTTP response.
func decodeErrorBody(t *testing.T, resp *http.Response) handler.ProblemDetails {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var got handler.ProblemDetails
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode body %q: %v", body, err)
	}
	return got
}

func TestRun_ErrorBody_SnippetNotFound_OverTCP(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/no-such-snippet")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", got)
	}
	body := decodeErrorBody(t, resp)
	if body.Code != handler.ErrCodeSnippetNotFound {
		t.Errorf("code = %q, want %q", body.Code, handler.ErrCodeSnippetNotFound)
	}
	if body.Snippet != "no-such-snippet" {
		t.Errorf("snippet = %q, want %q", body.Snippet, "no-such-snippet")
	}
}

func TestRun_ErrorBody_MethodNotAllowed_OverTCP(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)

	req, err := http.NewRequest(http.MethodPost, "http://"+h.jsonnet+"/jsonnet/whatever", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", got)
	}
	body := decodeErrorBody(t, resp)
	if body.Code != handler.ErrCodeMethodNotAllowed {
		t.Errorf("code = %q, want %q", body.Code, handler.ErrCodeMethodNotAllowed)
	}
}

func TestRun_ErrorBody_EvaluationFailed_OverTCP(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "broken"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken", "main.jsonnet"), []byte(`local x =`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t, []string{"--snippet-directory=" + dir}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/broken")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", got)
	}
	body := decodeErrorBody(t, resp)
	if body.Code != handler.ErrCodeEvaluationFailed {
		t.Errorf("code = %q, want %q", body.Code, handler.ErrCodeEvaluationFailed)
	}
	if body.Snippet != "broken" {
		t.Errorf("snippet = %q, want %q", body.Snippet, "broken")
	}
	// The detail is the scrubbed constant — the go-jsonnet diagnostic stays in
	// the server logs, never the body — but it must still be non-empty.
	if body.Detail == "" {
		t.Error("detail must not be empty")
	}
}

func TestRun_ErrorBody_EvaluationTimeout_OverTCP(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "slow"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "slow", "main.jsonnet"),
		[]byte(`local f(n) = if n == 0 then 0 else f(n-1) + 1; f(500)`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t, []string{
		"--snippet-directory=" + dir,
		"--evaluation-timeout=1us",
	}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/slow")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", got)
	}
	body := decodeErrorBody(t, resp)
	if body.Code != handler.ErrCodeEvaluationTimeout {
		t.Errorf("code = %q, want %q", body.Code, handler.ErrCodeEvaluationTimeout)
	}
	if body.Snippet != "slow" {
		t.Errorf("snippet = %q, want %q", body.Snippet, "slow")
	}
}

// ---- new in v2: --ext-var, --enable-flux-integration and friends -----------

func TestRun_ExtVarFlag_PopulatesHandlerExtVars(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "show"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "show", "main.jsonnet"),
		[]byte(`{ env: std.extVar("env") }`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := runInBackground(t,
		[]string{"--snippet-directory=" + dir, "--ext-var=env=dev"}, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/show")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"dev"`) {
		t.Errorf("body = %q, want it to contain \"dev\"", string(body))
	}
}

func TestRun_ExtVarFlag_OverlaysJaasExtVarEnvOnConflict(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "show"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "show", "main.jsonnet"),
		[]byte(`{ region: std.extVar("region") }`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Env says us-east-1; CLI -ext-var says us-west-2; CLI wins.
	h := runInBackground(t,
		[]string{"--snippet-directory=" + dir, "--ext-var=region=us-west-2"},
		[]string{"JAAS_EXT_VAR_region=us-east-1"})
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/show")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"us-west-2"`) {
		t.Errorf("body = %q, want CLI to override env (\"us-west-2\")", string(body))
	}
}

func TestRun_ExtVarFlag_InvalidFormatReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{"--ext-var=noequals"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (a malformed flag value is flag misuse); stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Invalid --ext-var") {
		t.Errorf("stderr = %q, want it to mention --ext-var", stderr.String())
	}
}

func TestRun_ExtVarFlag_EmptyKeyReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{"--ext-var==orphan-value"}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2; stderr=%q", code, stderr.String())
	}
}

func TestRun_FluxIntegration_DefaultDisabledLeavesOperatorOff(t *testing.T) {
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)
	if strings.Contains(h.stdout.String(), "Operator manager ready") {
		t.Errorf("operator booted with default flags; stdout=%s", h.stdout.String())
	}
}

func TestRun_FluxIntegration_InvalidRerenderRateReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{"--enable-flux-integration", "--rerender-rate=garbage"},
		nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (a malformed flag value is flag misuse); stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Invalid --rerender-rate") {
		t.Errorf("stderr = %q, want it to mention --rerender-rate", stderr.String())
	}
}

func TestRun_FluxIntegration_ZeroRerenderBurstReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{"--enable-flux-integration", "--rerender-burst=0"},
		nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (an out-of-range flag value is flag misuse); stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "rerender-burst") {
		t.Errorf("stderr = %q, want it to mention rerender-burst", stderr.String())
	}
}

func TestRun_FluxIntegration_BadKubeconfigPathReturnsOne(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	storage := t.TempDir()
	code := run([]string{
		"--enable-flux-integration",
		"--kubeconfig=" + missing,
		"--storage-path=" + storage,
		"--storage-base-url=http://example",
	}, nil, &stdout, &stderr, sigs)
	if code != 1 {
		t.Errorf("exit code = %d, want 1; stdout=%s; stderr=%s",
			code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Cannot load kubeconfig") {
		t.Errorf("expected 'Cannot load kubeconfig' in logs; got %q", stdout.String())
	}
}

func TestRun_FluxIntegration_MissingStoragePathReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	// Supply a base-url so we exit on the path check (guarded by
	// -storage-backend=local), not on the base-url check that runs first.
	code := run([]string{
		"--enable-flux-integration",
		"--storage-base-url=http://x",
	}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (a missing required flag combination is flag misuse)", code)
	}
	if !strings.Contains(stderr.String(), "storage-path") {
		t.Errorf("stderr = %q, want it to mention storage-path", stderr.String())
	}
}

func TestRun_FluxIntegration_MissingStorageBaseURLReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{
		"--enable-flux-integration",
		"--storage-path=" + t.TempDir(),
	}, nil, &stdout, &stderr, sigs)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (a missing required flag combination is flag misuse)", code)
	}
	if !strings.Contains(stderr.String(), "storage-base-url") {
		t.Errorf("stderr = %q, want it to mention storage-base-url", stderr.String())
	}
}

func TestRun_FluxIntegration_BadStoragePathReturnsOne(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{
		"--enable-flux-integration",
		"--storage-path=/proc/1/jaas-cannot-mkdir-here",
		"--storage-base-url=http://example",
	}, nil, &stdout, &stderr, sigs)
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "Cannot open storage") {
		t.Errorf("stdout = %q, want 'Cannot open storage'", stdout.String())
	}
}

func TestRun_FluxIntegration_UnknownBackendReturnsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sigs := make(chan os.Signal, 1)
	withRestoredSlogDefault(t)
	code := run([]string{
		"--enable-flux-integration",
		"--storage-base-url=http://x",
		"--storage-backend=disk",
	}, nil, &stdout, &stderr, sigs)
	// An out-of-set enum is a usage error caught by Flags.Validate at parse
	// time (exit 2), not a runtime failure (exit 1).
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "storage-backend") {
		t.Errorf("stderr = %q, want it to mention storage-backend", stderr.String())
	}
}

func TestRun_FluxIntegration_S3RequiresEndpointAndBucket(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing endpoint",
			args: []string{"--s3-bucket=b"},
			want: "s3-endpoint",
		},
		{
			name: "missing bucket",
			args: []string{"--s3-endpoint=s3.example"},
			want: "s3-bucket",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			sigs := make(chan os.Signal, 1)
			withRestoredSlogDefault(t)
			args := append([]string{
				"--enable-flux-integration",
				"--storage-base-url=http://x",
				"--storage-backend=s3",
			}, tc.args...)
			code := run(args, nil, &stdout, &stderr, sigs)
			if code != 2 {
				t.Errorf("exit code = %d, want 2 (a missing required flag combination is flag misuse)", code)
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr = %q, want it to mention %s", stderr.String(), tc.want)
			}
		})
	}
}

func TestLoadKubeconfig_NonexistentPathReturnsError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-file.yaml")
	if _, err := loadKubeconfig(missing); err == nil {
		t.Errorf("loadKubeconfig(%q) = nil, want error", missing)
	}
}

func TestLoadKubeconfig_EmptyPathDelegatesToCtrlGetConfig(t *testing.T) {
	// With no in-cluster credentials, no KUBECONFIG env, and no
	// $HOME/.kube/config available in the dev shell, ctrl.GetConfig should
	// return an error. We only assert "delegates" by observing the error
	// shape, not the specific text — which varies by k8s.io versions.
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir()) // no ~/.kube/config in this temp HOME
	if _, err := loadKubeconfig(""); err == nil {
		// If running inside a cluster, this path could actually succeed.
		// Skip rather than fail in that exotic environment.
		t.Skip("loadKubeconfig(empty) returned a config; running in-cluster?")
	}
}

func TestRun_ErrorBody_AllPathsCarryContentLengthHeader(t *testing.T) {
	// Confirms net/http auto-computes Content-Length for the JSON bodies, so
	// the bridge can stream-allocate without surprises.
	h := runInBackground(t, nil, nil)
	defer h.shutdown(t, 0)

	resp, err := http.Get("http://" + h.jsonnet + "/jsonnet/no-such")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Length") == "" {
		t.Errorf("Content-Length missing on 404; headers = %v", resp.Header)
	}
}

// The MCP transport is streamable HTTP (standing GET SSE stream, hanging
// POSTs); a whole-request read or write deadline severs those streams
// mid-session. Only the header read may be bounded (slowloris guard).
func TestNewMCPHTTPServer_BoundsOnlyHeaderRead(t *testing.T) {
	srv := newMCPHTTPServer(":8084", http.NotFoundHandler())
	if srv.ReadTimeout != 0 {
		t.Errorf("ReadTimeout = %v, want 0 — a request-read deadline severs the standing MCP streams", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0 — a write deadline severs the SSE stream", srv.WriteTimeout)
	}
	if srv.ReadHeaderTimeout <= 0 {
		t.Error("ReadHeaderTimeout must be set as the slowloris guard")
	}
	if srv.Addr != ":8084" {
		t.Errorf("Addr = %q", srv.Addr)
	}
}

const mcpTestProtocolVersion = "2025-06-18"

// serveMCP serves handler through newMCPHTTPServer on a loopback port.
func serveMCP(t *testing.T, handler http.Handler) (srv *http.Server, url string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv = newMCPHTTPServer(listener.Addr().String(), handler)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, "http://" + listener.Addr().String() + "/"
}

// mcpRequest sends one streamable-HTTP request, bound to session unless that is
// empty, and closes the response body when the test ends.
func mcpRequest(t *testing.T, client *http.Client, method, url, session, body string, wantStatus int) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build %s request: %v", method, err)
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
		req.Header.Set("Mcp-Protocol-Version", mcpTestProtocolVersion)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: status = %d, want %d", method, url, resp.StatusCode, wantStatus)
	}
	return resp
}

// openMCPStream initializes an MCP session at url and opens its standalone SSE
// stream, returning once the server is holding the stream open. The returned
// reader is positioned after the stream's first line.
func openMCPStream(t *testing.T, client *http.Client, url string) (session string, stream io.Reader) {
	t.Helper()
	post := func(session, body string, wantStatus int) http.Header {
		t.Helper()
		resp := mcpRequest(t, client, http.MethodPost, url, session, body, wantStatus)
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatalf("read POST response: %v", err)
		}
		return resp.Header
	}

	header := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+mcpTestProtocolVersion+
		`","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`, http.StatusOK)
	session = header.Get("Mcp-Session-Id")
	if session == "" {
		t.Fatal("initialize response carries no Mcp-Session-Id")
	}
	post(session, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, http.StatusAccepted)

	reader := bufio.NewReader(mcpRequest(t, client, http.MethodGet, url, session, "", http.StatusOK).Body)
	// The SDK flushes a comment line once the stream is acquired, so reading it
	// proves the handler is parked on the stream.
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read first stream line: %v", err)
	}
	if !strings.HasPrefix(line, ":") {
		t.Fatalf("first stream line = %q, want an SSE comment", line)
	}
	return session, reader
}

// A connected MCP client keeps an SSE stream open for the whole session, and
// http.Server.Shutdown waits for active requests without cancelling them, so
// the server has to end the stream itself.
func TestNewMCPHTTPServer_ShutdownEndsOpenStream(t *testing.T) {
	srv, url := serveMCP(t, mcp.NewHTTPHandler(mcp.Config{Version: "test", Logger: discardLogger()}))

	// Shutdown waits 5s on a connection that never sent a request, and a client
	// transport may leave such a spare dial behind. A dedicated transport whose
	// idle connections are closed first keeps the bound below meaningful.
	transport := &http.Transport{}
	openMCPStream(t, &http.Client{Transport: transport}, url)
	transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with an open MCP stream: %v", err)
	}
}

// A tool call that is running when Shutdown starts still delivers its result:
// the tool here returns only after the standing stream has ended.
func TestNewMCPHTTPServer_ShutdownDeliversRunningToolCall(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "gated"}, func(context.Context, *mcpsdk.CallToolRequest, struct{}) (*mcpsdk.CallToolResult, any, error) {
		close(started)
		<-release
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "gated-result"}}}, nil, nil
	})
	srv, url := serveMCP(t, mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
	client := &http.Client{Transport: &http.Transport{}}
	session, stream := openMCPStream(t, client, url)

	go func() {
		_, _ = io.Copy(io.Discard, stream)
		// Leaves a server that cancels every request time to drop the call too.
		time.Sleep(200 * time.Millisecond)
		close(release)
	}()
	shutdown := make(chan error, 1)
	go func() {
		<-started
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdown <- srv.Shutdown(ctx)
		// Ends the stream, and with it the tool, when Shutdown did not.
		_ = srv.Close()
	}()

	resp := mcpRequest(t, client, http.MethodPost, url, session,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gated","arguments":{}}}`, http.StatusOK)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read tool call response: %v", err)
	}
	if !strings.Contains(string(body), "gated-result") {
		t.Errorf("tool call response = %q, want the tool's result", body)
	}
	if err := <-shutdown; err != nil {
		t.Errorf("Shutdown with a tool call running: %v", err)
	}
}
