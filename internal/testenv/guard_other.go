//go:build !unix

/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package testenv

import "os"

// guard only owns the private directory of a control plane: without sh and ps
// nothing ends the processes of a test run that is cut short.
type guard struct {
	dir string
}

func (g *guard) start() (string, error) {
	dir, err := os.MkdirTemp("", "envtest-guard-")
	g.dir = dir
	return dir, err
}

func (g *guard) close() error {
	return os.RemoveAll(g.dir)
}

func watchSignals() {}
