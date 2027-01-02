//go:build unix

/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package testenv

import (
	"bufio"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

//go:embed guard.sh
var guardScript string

// guard is the process that ends a control plane once this process is gone.
type guard struct {
	// mu serialises the conversation with the process: the signal handler can
	// ask for a sweep while the guard is started or closed.
	mu      sync.Mutex
	cmd     *exec.Cmd // nil unless the process runs
	dir     string
	stdin   io.WriteCloser
	answers *bufio.Reader
}

// start creates the private directory of a control plane and returns it once the
// guard has shown that it can sweep.
func (g *guard) start() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	temp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(temp, "envtest-guard-")
	if err != nil {
		return "", err
	}
	if err := g.spawn(dir); err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	if err := g.ask(); err != nil {
		return "", errors.Join(err, g.end())
	}
	return dir, nil
}

func (g *guard) spawn(dir string) error {
	cmd := exec.Command("sh", "-c", guardScript) // #nosec G204 -- the script is embedded, the directory travels in the environment
	cmd.Env = append(os.Environ(), "GUARD_DIR="+dir)
	// A group of its own keeps signals to the group of the tests away from it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	g.cmd, g.dir, g.stdin, g.answers = cmd, dir, stdin, bufio.NewReader(stdout)
	return nil
}

// sweep ends every process of the control plane. It does nothing without a
// running guard.
func (g *guard) sweep() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd == nil {
		return nil
	}
	return g.ask()
}

func (g *guard) ask() error {
	if _, err := io.WriteString(g.stdin, "sweep\n"); err != nil {
		return fmt.Errorf("ask the guard for a sweep: %w", err)
	}
	if _, err := g.answers.ReadString('\n'); err != nil {
		return fmt.Errorf("wait for the sweep of the guard: %w", err)
	}
	return nil
}

// close lets the guard sweep, remove the private directory and exit. It does
// nothing without a running guard.
func (g *guard) close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cmd == nil {
		return nil
	}
	return g.end()
}

func (g *guard) end() error {
	_ = g.stdin.Close()
	err := g.cmd.Wait()
	g.cmd = nil
	if err != nil {
		return errors.Join(fmt.Errorf("guard of %s: %w", g.dir, err), os.RemoveAll(g.dir))
	}
	return nil
}

// watchSignals sweeps every control plane before INT or TERM ends the process.
// The exit status stays that of the signal.
func watchSignals() {
	if !flag.Parsed() {
		// A TestMain can launch a control plane before m.Run parses the flags.
		flag.Parse()
	}
	fuzz := flag.Lookup("test.fuzz")
	signals := watched(fuzz != nil && fuzz.Value.String() != "", signal.Ignored)
	if len(signals) == 0 {
		return // Notify without a signal would subscribe to all of them
	}
	received := make(chan os.Signal, 1)
	signal.Notify(received, signals...)
	go func() {
		sig := (<-received).(syscall.Signal)
		registry.Lock() // never released: nothing starts or stops from here on
		for c := range planes {
			// A guard that fails here still sweeps at the end of this process.
			_ = c.guard.sweep()
		}
		signal.Reset(sig)
		_ = syscall.Kill(os.Getpid(), sig)
		time.Sleep(time.Second)
		os.Exit(128 + int(sig))
	}()
}

// watched names the signals to handle. An ignored signal stays ignored, and the
// fuzz coordinator keeps INT, on which it saves its findings.
func watched(fuzzing bool, ignored func(os.Signal) bool) []os.Signal {
	var signals []os.Signal
	if !fuzzing && !ignored(syscall.SIGINT) {
		signals = append(signals, syscall.SIGINT)
	}
	if !ignored(syscall.SIGTERM) {
		signals = append(signals, syscall.SIGTERM)
	}
	return signals
}
