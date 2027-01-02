//go:build unix

/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package testenv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// childMode selects what TestGuardChild does. Without it the test is skipped.
const childMode = "TESTENV_CHILD"

const (
	modeWait        = "wait"         // launch, then wait to be ended
	modeStop        = "stop"         // launch, stop, check that nothing is left
	modeFailedStart = "failed-start" // the same for a launch that fails
)

// readyFile appears in the temporary directory of the child once its control
// plane runs, and holds the pid of the guard.
const readyFile = "ready"

// TestGuardChild is the process TestGuard ends.
func TestGuardChild(t *testing.T) {
	mode := os.Getenv(childMode)
	if mode == "" {
		t.Skip("runs only as the child of TestGuard")
	}
	temp := os.TempDir()
	if mode == modeFailedStart {
		c, err := Launch(Options{CRDDirectoryPaths: []string{filepath.Join(temp, "missing")}})
		if err == nil {
			_ = c.Stop()
			t.Fatal("a missing CRD path did not fail the launch")
		}
		requireNothingLeft(t, temp)
		return
	}
	c, err := Launch(Options{})
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(temp, readyFile)
	if err := os.WriteFile(ready+".tmp", []byte(strconv.Itoa(c.guard.cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ready+".tmp", ready); err != nil {
		t.Fatal(err)
	}
	// The parent closes stdin to let this process go on.
	_, _ = io.Copy(io.Discard, os.Stdin)
	if mode == modeStop {
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		requireNothingLeft(t, temp)
	}
}

// requireNothingLeft checks from inside the child, before the end of the process
// makes the guard clean up anyway.
func requireNothingLeft(t *testing.T, temp string) {
	t.Helper()
	if left := controlPlanePIDs(t, temp); len(left) > 0 {
		t.Errorf("processes %v outlived the control plane", left)
	}
	if dirs := leftovers(t, temp); len(dirs) > 0 {
		t.Errorf("%v outlived the control plane", dirs)
	}
}

func TestGuard(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("envtest assets not available (set KUBEBUILDER_ASSETS or run inside the dev shell)")
	}
	const both = 2
	tests := []struct {
		name string
		mode string
		// running is how many processes of the control plane the cut waits for.
		// A single one is etcd, so the cut hits the middle of the start.
		running int
		timeout string
		// cut ends the child. Without it the child ends by itself.
		cut func(t *testing.T, c *child)
		// signal is what the child must die of; 0 expects the exit code.
		signal syscall.Signal
		code   int
		// swept requires that the child itself left no process behind.
		swept bool
		// unguarded expects the processes to stay.
		unguarded bool
	}{
		{name: "KILL", mode: modeWait, running: both, cut: send(syscall.SIGKILL), signal: syscall.SIGKILL},
		{name: "TERM", mode: modeWait, running: both, cut: send(syscall.SIGTERM), signal: syscall.SIGTERM, swept: true},
		{name: "INT", mode: modeWait, running: both, cut: send(syscall.SIGINT), signal: syscall.SIGINT, swept: true},
		{name: "INT during the start", mode: modeWait, running: 1, cut: send(syscall.SIGINT), signal: syscall.SIGINT, swept: true},
		{name: "test timeout", mode: modeWait, running: 1, timeout: "15s", code: 2},
		{name: "failed start", mode: modeFailedStart, running: both, swept: true},
		{name: "normal stop", mode: modeStop, running: both, cut: closeStdin, swept: true},
		{name: "control without a guard", mode: modeWait, running: both, cut: killUnguarded, signal: syscall.SIGKILL, unguarded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := startChild(t, tt.mode, tt.timeout)
			c.await(t, "the control plane runs", 2*time.Minute, func() bool {
				return len(controlPlanePIDs(t, c.temp)) >= tt.running
			})
			if tt.running == both && tt.cut != nil {
				c.await(t, "the child is ready", 2*time.Minute, func() bool { return c.guardPID() > 0 })
			}
			if tt.cut != nil {
				tt.cut(t, c)
			}
			select {
			case <-c.exited:
			case <-time.After(2 * time.Minute):
				t.Fatalf("the child did not end:\n%s", c.output.String())
			}
			atExit := controlPlanePIDs(t, c.temp)
			cutAt := time.Now()

			status := c.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if tt.signal != 0 {
				if !status.Signaled() || status.Signal() != tt.signal {
					t.Errorf("the child ended with %v, want signal %v:\n%s", c.cmd.ProcessState, tt.signal, c.output.String())
				}
			} else if !status.Exited() || status.ExitStatus() != tt.code {
				t.Errorf("the child ended with %v, want exit status %d:\n%s", c.cmd.ProcessState, tt.code, c.output.String())
			}
			if tt.unguarded {
				time.Sleep(3 * time.Second)
				if left := controlPlanePIDs(t, c.temp); len(left) != both {
					t.Errorf("%d processes left without a guard, want %d: the other cases prove nothing", len(left), both)
				}
				return
			}
			if tt.swept && len(atExit) > 0 {
				t.Errorf("processes %v were left when the child had ended", atExit)
			}
			poll(t, "no process is left", 10*time.Second, func() bool { return len(controlPlanePIDs(t, c.temp)) == 0 })
			gone := time.Since(cutAt)
			poll(t, "the private directory is gone", 30*time.Second, func() bool {
				return len(glob(t, c.temp, "envtest-guard-*")) == 0
			})
			t.Logf("%d processes left at the exit, none after %v", len(atExit), gone.Round(time.Millisecond))
			if tt.running == both {
				// A cut in the middle of the start can leave the serving
				// certificates, which envtest creates outside the private directory.
				if dirs := leftovers(t, c.temp); len(dirs) > 0 {
					t.Errorf("%v left behind", dirs)
				}
			}
		})
	}
}

func TestWatched(t *testing.T) {
	ignoring := func(ignored ...os.Signal) func(os.Signal) bool {
		return func(s os.Signal) bool { return slices.Contains(ignored, s) }
	}
	tests := []struct {
		name    string
		fuzzing bool
		ignored func(os.Signal) bool
		want    []os.Signal
	}{
		{"test run", false, ignoring(), []os.Signal{syscall.SIGINT, syscall.SIGTERM}},
		{"fuzzing leaves INT to the coordinator", true, ignoring(), []os.Signal{syscall.SIGTERM}},
		{"ignored INT stays ignored", false, ignoring(syscall.SIGINT), []os.Signal{syscall.SIGTERM}},
		{"ignored TERM stays ignored", false, ignoring(syscall.SIGTERM), []os.Signal{syscall.SIGINT}},
		{"nothing to handle", true, ignoring(syscall.SIGTERM), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := watched(tt.fuzzing, tt.ignored); !slices.Equal(got, tt.want) {
				t.Errorf("watched() = %v, want %v", got, tt.want)
			}
		})
	}
}

// child is this test binary, running TestGuardChild in a temporary directory of
// its own.
type child struct {
	cmd    *exec.Cmd
	temp   string
	stdin  io.Closer
	output *bytes.Buffer // complete once exited is closed
	exited chan struct{}
}

func startChild(t *testing.T, mode, timeout string) *child {
	t.Helper()
	if timeout == "" {
		timeout = "5m"
	}
	c := &child{temp: t.TempDir(), output: &bytes.Buffer{}, exited: make(chan struct{})}
	c.cmd = exec.Command(os.Args[0], "-test.run=^TestGuardChild$", "-test.timeout="+timeout)
	c.cmd.Env = append(os.Environ(), childMode+"="+mode, "TMPDIR="+c.temp)
	c.cmd.Stdout = c.output
	c.cmd.Stderr = c.output
	stdin, err := c.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	c.stdin = stdin

	// A shell can start the tests with INT ignored, which a child inherits. A
	// handled signal goes back to its default action in the child.
	handled := make(chan os.Signal, 1)
	signal.Notify(handled, syscall.SIGINT)
	err = c.cmd.Start()
	signal.Stop(handled)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = c.cmd.Wait()
		close(c.exited)
	}()
	t.Cleanup(func() {
		_ = c.cmd.Process.Kill()
		<-c.exited
		// Nothing may outlive this test either, whatever it found.
		poll(t, "the processes of the child are ended", 10*time.Second, func() bool {
			left := controlPlanePIDs(t, c.temp)
			for _, pid := range left {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			return len(left) == 0
		})
	})
	return c
}

// guardPID is the pid the child reported, or 0 while it has not.
func (c *child) guardPID() int {
	raw, err := os.ReadFile(filepath.Join(c.temp, readyFile))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil {
		return 0
	}
	return pid
}

// await polls until the condition holds and fails when the child ends first.
func (c *child) await(t *testing.T, what string, limit time.Duration, condition func() bool) {
	t.Helper()
	poll(t, what, limit, func() bool {
		select {
		case <-c.exited:
			t.Fatalf("the child ended before %s:\n%s", what, c.output.String())
		default:
		}
		return condition()
	})
}

func send(sig syscall.Signal) func(*testing.T, *child) {
	return func(t *testing.T, c *child) {
		t.Helper()
		if err := c.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
}

func closeStdin(t *testing.T, c *child) {
	t.Helper()
	if err := c.stdin.Close(); err != nil {
		t.Fatal(err)
	}
}

func killUnguarded(t *testing.T, c *child) {
	t.Helper()
	pid := c.guardPID()
	if pid <= 1 {
		// kill(0) would hit the process group of this test.
		t.Fatalf("the child reported the guard pid %d", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	send(syscall.SIGKILL)(t, c)
}

func poll(t *testing.T, what string, limit time.Duration, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !condition(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", limit, what)
		}
	}
}

// controlPlanePIDs finds the etcd and kube-apiserver processes whose private
// directory lies in temp.
func controlPlanePIDs(t *testing.T, temp string) []int {
	t.Helper()
	out, err := exec.Command("ps", "-ww", "-U", strconv.Itoa(os.Getuid()), "-o", "pid=", "-o", "args=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	private := filepath.Join(temp, "envtest-guard-")
	var pids []int
	for line := range strings.Lines(string(out)) {
		if !strings.Contains(line, "--data-dir="+private) && !strings.Contains(line, "--cert-dir="+private) {
			continue
		}
		pid, err := strconv.Atoi(strings.Fields(line)[0])
		if err != nil {
			t.Fatal(errors.Join(fmt.Errorf("unexpected line of ps: %q", line), err))
		}
		pids = append(pids, pid)
	}
	return pids
}

// leftovers lists the directories envtest and the guard create.
func leftovers(t *testing.T, temp string) []string {
	t.Helper()
	return append(glob(t, temp, "envtest-*"), glob(t, temp, "k8s_test_framework_*")...)
}

func glob(t *testing.T, temp, pattern string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(temp, pattern))
	if err != nil {
		t.Fatal(err)
	}
	return found
}
