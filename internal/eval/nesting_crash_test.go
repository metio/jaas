/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package eval

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/go-jsonnet"
)

// crashDepth nests far enough to exhaust Go's 1 GB goroutine stack inside
// go-jsonnet's recursive-descent parser (about 2.9 KB of stack per bracket
// level), which ends the whole process with an unrecoverable
// "fatal error: stack overflow".
const crashDepth = 400_000

// deepArray returns a syntactically balanced array nested depth levels deep.
func deepArray(depth int) string {
	return strings.Repeat("[", depth) + strings.Repeat("]", depth)
}

// deepNestingCases are the surfaces through which caller-controlled Jsonnet
// source reaches go-jsonnet's parser. Each case runs in a child process,
// because a stack overflow cannot be recovered and would otherwise take the
// test binary down with it.
var deepNestingCases = map[string]func() error{
	"anonymous-snippet": func() error {
		_, err := EvaluateAnonymousSnippet(context.Background(), "deep", deepArray(crashDepth), Options{})
		return err
	},
	"imported-library": func() error {
		_, err := EvaluateAnonymousSnippet(context.Background(), "deep", `import "lib/deep.libsonnet"`, Options{
			Importer: &InMemoryImporter{Libraries: map[string]Library{
				"lib": {Files: map[string]string{"deep.libsonnet": deepArray(crashDepth)}},
			}},
		})
		return err
	},
	"entry-file": func() error {
		_, err := EvaluateFile(context.Background(), "main.jsonnet", Options{
			Importer: &jsonnet.MemoryImporter{Data: map[string]jsonnet.Contents{
				"main.jsonnet": jsonnet.MakeContents(deepArray(crashDepth)),
			}},
		})
		return err
	},
	"ext-code": func() error {
		_, err := EvaluateAnonymousSnippet(context.Background(), "deep", `std.extVar("v")`, Options{
			ExtCode: map[string]string{"v": deepArray(crashDepth)},
		})
		return err
	},
	"tla-code": func() error {
		_, err := EvaluateAnonymousSnippet(context.Background(), "deep", `function(v) v`, Options{
			TLACode: map[string]string{"v": deepArray(crashDepth)},
		})
		return err
	},
}

const deepNestingChildEnv = "JAAS_EVAL_DEEP_NESTING_CASE"

// TestDeepNestingChild is the child half of TestDeepNesting_IsAnErrorNotACrash.
// It does nothing unless the parent re-executes the test binary with
// deepNestingChildEnv naming a case.
func TestDeepNestingChild(t *testing.T) {
	name := os.Getenv(deepNestingChildEnv)
	if name == "" {
		t.Skip("child process of TestDeepNesting_IsAnErrorNotACrash")
	}
	err := deepNestingCases[name]()
	if err == nil {
		t.Fatalf("%s: deeply nested source evaluated without error", name)
	}
	if !strings.Contains(err.Error(), ErrNestingTooDeep.Error()) {
		t.Fatalf("%s: got error %v, want it to report %v", name, err, ErrNestingTooDeep)
	}
}

func TestDeepNesting_IsAnErrorNotACrash(t *testing.T) {
	if testing.Short() {
		t.Skip("re-executes the test binary once per case")
	}
	for name := range deepNestingCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// #nosec G204 -- re-executes this test binary with a fixed argument list.
			cmd := exec.Command(os.Args[0], "-test.run=^TestDeepNestingChild$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%s", deepNestingChildEnv, name))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("child process for %s failed: %v\n%s", name, err, firstBytes(out, 4096))
			}
		})
	}
}

// firstBytes keeps a crashing child's output readable: a stack overflow dumps
// hundreds of thousands of identical frames.
func firstBytes(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return b[:n]
}
