/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

// Package testenv starts the envtest control planes of the test suite. Each one
// is watched by a guard process that ends its etcd and kube-apiserver as soon as
// the test process is gone, whatever ended it.
package testenv

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// WebhookInstallOptions are the webhooks envtest installs into a control plane.
type WebhookInstallOptions = envtest.WebhookInstallOptions

// Options select what a control plane is started with.
type Options struct {
	// CRDDirectoryPaths hold the CRD manifests to install. A missing path is an
	// error.
	CRDDirectoryPaths     []string
	CRDs                  []*apiextensionsv1.CustomResourceDefinition
	WebhookInstallOptions WebhookInstallOptions
}

// ControlPlane is a running etcd and kube-apiserver.
type ControlPlane struct {
	*envtest.Environment
	guard guard
}

// phase is where a control plane stands in its lifecycle.
type phase int

const (
	absent phase = iota // never launched, or stopped
	starting
	running
	stopping
)

// event is what happens to a control plane.
type event int

const (
	launch event = iota
	started
	failed
	stop
	stopped
)

// action is what a transition asks its caller to do.
type action int

const (
	none action = iota
	startUp
	shutDown
)

// next decides every transition of a control plane. An event that means nothing
// in a phase changes nothing.
func next(p phase, e event) (phase, action) {
	switch {
	case p == absent && e == launch:
		return starting, startUp
	case p == starting && e == started:
		return running, none
	case p == starting && e == failed, p == running && e == stop:
		return stopping, shutDown
	case p == stopping && e == stopped:
		return absent, none
	default:
		return p, none
	}
}

var (
	// registry guards planes. The signal handler takes it and never returns it,
	// so no control plane changes its phase while the process ends.
	registry sync.Mutex
	// planes holds the phase of every control plane that is not absent.
	planes = map[*ControlPlane]phase{}
	// watchOnce installs the signal handler with the first control plane.
	watchOnce sync.Once
)

func (c *ControlPlane) apply(e event) action {
	registry.Lock()
	defer registry.Unlock()
	p, a := next(planes[c], e)
	if p == absent {
		delete(planes, c)
	} else {
		planes[c] = p
	}
	return a
}

// Start launches a control plane that is stopped when the test ends. It skips
// the test when KUBEBUILDER_ASSETS names no envtest binaries.
func Start(tb testing.TB, o Options) *ControlPlane {
	tb.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		tb.Skip("envtest assets not available (set KUBEBUILDER_ASSETS or run inside the dev shell)")
	}
	c, err := Launch(o)
	if err != nil {
		tb.Fatalf("envtest start: %v", err)
	}
	tb.Cleanup(func() {
		if err := c.Stop(); err != nil {
			tb.Errorf("envtest stop: %v", err)
		}
	})
	return c
}

// Launch starts a control plane that outlives a single test. Main stops it once
// every test of the binary has run.
func Launch(o Options) (*ControlPlane, error) {
	watchOnce.Do(watchSignals)
	c := &ControlPlane{Environment: &envtest.Environment{
		CRDDirectoryPaths:     o.CRDDirectoryPaths,
		ErrorIfCRDPathMissing: true,
		CRDs:                  o.CRDs,
		WebhookInstallOptions: o.WebhookInstallOptions,
	}}
	c.apply(launch)
	if err := c.start(); err != nil {
		if c.apply(failed) == shutDown {
			err = errors.Join(err, c.shutDown())
		}
		return nil, err
	}
	c.apply(started)
	return c, nil
}

func (c *ControlPlane) start() error {
	dir, err := c.guard.start()
	if err != nil {
		return fmt.Errorf("start the guard, which needs sh and ps: %w", err)
	}
	// The guard recognises the processes by these two directories.
	etcd := filepath.Join(dir, "etcd")
	apiServer := filepath.Join(dir, "kube-apiserver")
	for _, d := range []string{etcd, apiServer} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return err
		}
	}
	c.ControlPlane.Etcd = &envtest.Etcd{DataDir: etcd}
	c.ControlPlane.GetAPIServer().CertDir = apiServer
	if _, err := c.Environment.Start(); err != nil {
		return err
	}
	// envtest puts the serving certificates into the temporary directory itself.
	certs := filepath.Join(dir, "serving-certs")
	if err := os.Rename(c.WebhookInstallOptions.LocalServingCertDir, certs); err != nil {
		return err
	}
	c.WebhookInstallOptions.LocalServingCertDir = certs
	return nil
}

// Stop ends the control plane and returns once none of its processes is left.
// Only the first call does anything.
func (c *ControlPlane) Stop() error {
	if c.apply(stop) != shutDown {
		return nil
	}
	return c.shutDown()
}

func (c *ControlPlane) shutDown() error {
	// The guard ends whatever envtest could not stop, so only its own error
	// means that something may be left.
	if err := c.Environment.Stop(); err != nil {
		log.Printf("envtest stop: %v", err)
	}
	err := c.guard.close()
	c.apply(stopped)
	return err
}

// Main runs the tests of a binary, stops the control planes they left running
// and returns the exit code.
func Main(m *testing.M) int {
	code := m.Run()
	registry.Lock()
	left := make([]*ControlPlane, 0, len(planes))
	for c := range planes {
		left = append(left, c)
	}
	registry.Unlock()
	for _, c := range left {
		if err := c.Stop(); err != nil {
			log.Printf("envtest stop: %v", err)
			code = max(code, 1)
		}
	}
	return code
}
