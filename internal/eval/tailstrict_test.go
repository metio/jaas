/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package eval

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/google/go-jsonnet"
)

// tailstrictLoop is a flat, tiny program that iterates a million times
// through a tailstrict self-call. Unbounded, go-jsonnet recurses in Go on
// every iteration and overflows the goroutine stack.
const tailstrictLoop = `local f(n, acc) = if n == 0 then acc else f(n - 1, acc + 1) tailstrict; f(1000000, 0)`

const maxFramesExceeded = "max stack frames exceeded"

// tailstrictChildEnv names the case a re-executed test binary runs. A Go
// stack overflow is a fatal error that no recover catches, so the cases that
// would overflow without the bound run in a child process: an unbounded
// evaluation kills the child, not the test binary.
const tailstrictChildEnv = "JAAS_EVAL_TAILSTRICT_CHILD"

// tailstrictChildCases are evaluated in the child process. Each one must
// fail with an ordinary MaxStack error.
var tailstrictChildCases = map[string]func() (string, error){
	"snippet": func() (string, error) {
		return EvaluateAnonymousSnippet(context.Background(), "main.jsonnet", tailstrictLoop,
			Options{MaxStack: 500, Timeout: time.Minute})
	},
	"in-memory-import": func() (string, error) {
		return EvaluateAnonymousSnippet(context.Background(), "main.jsonnet",
			`(import 'loop/main.libsonnet').run(1000000)`,
			Options{MaxStack: 500, Timeout: time.Minute, Importer: &InMemoryImporter{
				Libraries: map[string]Library{"loop": {Files: map[string]string{
					"main.libsonnet":   `{ run(n):: (import 'helper.libsonnet').count(n, 0) }`,
					"helper.libsonnet": `{ count(n, acc):: if n == 0 then acc else self.count(n - 1, acc + 1) tailstrict }`,
				}}},
			}})
	},
	"file": func() (string, error) {
		dir := os.Getenv(tailstrictChildEnv + "_DIR")
		return EvaluateFile(context.Background(), filepath.Join(dir, "main.jsonnet"),
			Options{MaxStack: 500, Timeout: time.Minute, Importer: &jsonnet.FileImporter{}})
	},
	"ext-code": func() (string, error) {
		return EvaluateAnonymousSnippet(context.Background(), "main.jsonnet", `std.extVar('loop')`,
			Options{MaxStack: 500, Timeout: time.Minute, ExtCode: map[string]string{"loop": tailstrictLoop}})
	},
	"tla-code": func() (string, error) {
		return EvaluateAnonymousSnippet(context.Background(), "main.jsonnet", `function(loop) loop`,
			Options{MaxStack: 500, Timeout: time.Minute, TLACode: map[string]string{"loop": tailstrictLoop}})
	},
}

// TestTailstrictChild is the child half of TestEvaluate_TailstrictRecursionIsBoundedByMaxStack.
// It only runs when re-executed with tailstrictChildEnv set.
func TestTailstrictChild(t *testing.T) {
	name := os.Getenv(tailstrictChildEnv)
	if name == "" {
		t.Skip("runs only as the child of TestEvaluate_TailstrictRecursionIsBoundedByMaxStack")
	}
	// A smaller goroutine stack limit makes an unbounded evaluation crash in
	// a fraction of the time the 1 GB default takes; a bounded one stays far
	// below it.
	debug.SetMaxStack(64 << 20)
	_, err := tailstrictChildCases[name]()
	if err == nil {
		t.Fatalf("%s: evaluation succeeded, want %q", name, maxFramesExceeded)
	}
	if !strings.Contains(err.Error(), maxFramesExceeded) {
		t.Fatalf("%s: err = %v, want %q", name, err, maxFramesExceeded)
	}
}

func TestEvaluate_TailstrictRecursionIsBoundedByMaxStack(t *testing.T) {
	if os.Getenv(tailstrictChildEnv) != "" {
		t.Skip("parent test")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.jsonnet"), `(import 'loop.libsonnet')(1000000)`)
	writeFile(t, filepath.Join(dir, "loop.libsonnet"),
		`local f(n, acc) = if n == 0 then acc else f(n - 1, acc + 1) tailstrict; function(n) f(n, 0)`)

	for name := range tailstrictChildCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestTailstrictChild$", "-test.count=1") // #nosec G204 -- re-executes this test binary
			cmd.Env = append(os.Environ(), tailstrictChildEnv+"="+name, tailstrictChildEnv+"_DIR="+dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("child %s failed: %v\n%s", name, err, tail(out, 2000))
			}
		})
	}
}

// A tailstrict loop well within MaxStack still evaluates to the same result.
// Its arguments stay lazy, so each iteration also counts a frame for forcing
// the previous iteration's argument, about two frames per iteration.
func TestEvaluate_TailstrictBelowMaxStackStillEvaluates(t *testing.T) {
	got, err := EvaluateAnonymousSnippet(context.Background(), "main.jsonnet",
		`local f(n, acc) = if n == 0 then acc else f(n - 1, acc + 1) tailstrict; f(200, 0)`,
		Options{MaxStack: 500})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(got) != "200" {
		t.Errorf("got %q, want 200", got)
	}
}

// Every syntactic position a call can sit in is reached: object fields,
// local binds, comprehensions, default arguments, and assertions.
func TestEvaluate_TailstrictIsBoundedInEveryPosition(t *testing.T) {
	const loop = `local f(n) = if n == 0 then 0 else f(n - 1) tailstrict; `
	for name, body := range map[string]string{
		"object field":         `{ a: f(1000) }`,
		"local bind":           `local x = f(1000); x`,
		"array comprehension":  `[f(n) for n in [1000]]`,
		"object comprehension": `{ [std.toString(n)]: f(n) for n in [1000] }`,
		"default argument":     `local g(x = f(1000)) = x; g()`,
		"assertion":            `assert f(1000) == 0; true`,
		"nested function":      `local h() = function() f(1000); h()()`,
		"conditional":          `if true then f(1000) else 0`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := EvaluateAnonymousSnippet(context.Background(), "main.jsonnet", loop+body,
				Options{MaxStack: 500})
			if err == nil || !strings.Contains(err.Error(), maxFramesExceeded) {
				t.Fatalf("err = %v, want %q", err, maxFramesExceeded)
			}
		})
	}
}

// An anonymous snippet keeps the empty import-from path go-jsonnet gives it:
// std.thisFile stays empty, and its imports resolve from the importer's
// entry location.
func TestEvaluateAnonymousSnippet_ThisFileIsEmpty(t *testing.T) {
	got, err := EvaluateAnonymousSnippet(context.Background(), "main.jsonnet", `std.thisFile`, Options{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(got) != `""` {
		t.Errorf("std.thisFile = %s, want \"\"", got)
	}
}

// importstr returns a file verbatim even when the same file is also imported
// as code.
func TestEvaluate_ImportstrKeepsTailstrictText(t *testing.T) {
	src := `local f(n) = if n == 0 then 0 else f(n - 1) tailstrict; f(3)`
	got, err := EvaluateAnonymousSnippet(context.Background(), "main.jsonnet",
		`{ code: import 'lib/f.jsonnet', text: importstr 'lib/f.jsonnet' }`,
		Options{Importer: &InMemoryImporter{Libraries: map[string]Library{
			"lib": {Files: map[string]string{"f.jsonnet": src}},
		}}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got, `tailstrict; f(3)`) {
		t.Errorf("got %s, want the importstr text to keep its tailstrict keyword", got)
	}
}

// An import that does not resolve fails only when the evaluation reaches it.
func TestEvaluate_UnreachedBrokenImportDoesNotFail(t *testing.T) {
	got, err := EvaluateAnonymousSnippet(context.Background(), "main.jsonnet",
		`if false then import 'missing.libsonnet' else 1`,
		Options{Importer: &InMemoryImporter{}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(got) != "1" {
		t.Errorf("got %q, want 1", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tail(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}
