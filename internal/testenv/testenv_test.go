/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package testenv

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(Main(m))
}

func TestNext(t *testing.T) {
	type state struct {
		phase phase
		event event
	}
	type step struct {
		phase  phase
		action action
	}
	transitions := map[state]step{
		{absent, launch}:    {starting, startUp},
		{starting, started}: {running, none},
		{starting, failed}:  {stopping, shutDown},
		{running, stop}:     {stopping, shutDown},
		{stopping, stopped}: {absent, none},
	}
	for _, p := range []phase{absent, starting, running, stopping} {
		for _, e := range []event{launch, started, failed, stop, stopped} {
			want, ok := transitions[state{p, e}]
			if !ok {
				want = step{p, none}
			}
			gotPhase, gotAction := next(p, e)
			if got := (step{gotPhase, gotAction}); got != want {
				t.Errorf("next(%d, %d) = %+v, want %+v", p, e, got, want)
			}
		}
	}
}

func TestStopTwice(t *testing.T) {
	c := Start(t, Options{})
	if err := c.Stop(); err != nil {
		t.Fatalf("first stop: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Errorf("second stop: %v", err)
	}
}
