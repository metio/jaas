/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package eval

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNestingDepth(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want int
	}{
		{"empty", ``, 0},
		{"scalar", `1`, 0},
		{"flat array", `[1, 2, 3]`, 1},
		{"nested brackets", `{ a: [ (1) ] }`, 3},
		{"siblings do not add up", `[[1], [2], [3]]`, 2},
		{"brackets in a double-quoted string", `"[[[[" + 1`, 0},
		{"escaped quote in a string", `"\"[[[" + 1`, 0},
		{"brackets in a single-quoted string", `'{{{{'`, 0},
		{"verbatim string with doubled quote", `@"a""[[[["`, 0},
		{"brackets in a line comment", "// [[[[\n1", 0},
		{"brackets in a hash comment", "# [[[[\n1", 0},
		{"brackets in a block comment", "/* [[[[ */ [1]", 1},
		{"brackets in a text block", "|||\n  [[[[\n|||", 0},
		{"code after a text block", "[|||\n  [[[[\n|||, [1]]", 2},
		{"local chain", `local a = 1; local b = 2; local c = 3; a`, 3},
		{"local binds are siblings", `local a = if x then 1 else 2, b = if y then 3 else 4; a`, 2},
		{"assert chain", `assert true; assert true; 1`, 2},
		{"if-else chain", `if a then 1 else if b then 2 else if c then 3 else 4`, 3},
		{"function and its parameters", `function(x) function(y) x + y`, 3},
		{"object fields reset", `{ a: if x then 1 else 2, b: if x then 1 else 2 }`, 2},
		{"object local and assert", `{ local a = 1, assert true, b: a }`, 2},
		{"unary chain", `- - - ! ~1`, 5},
		{"unary run after a binary operator", `a ---b`, 2},
		{"binary operators do not nest", `a - b + c * d != e`, 0},
		{"number with exponent", `1e-5 - 2E+3`, 0},
		{"import chain", `import import import 'x'`, 3},
		{"stray closer", `]]]] [1]`, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nestingDepth(tt.src, MaxNestingDepth); got != tt.want {
				t.Errorf("nestingDepth(%q) = %d, want %d", tt.src, got, tt.want)
			}
		})
	}
}

// Each construct below makes go-jsonnet's parser recurse once per repetition,
// so a long enough chain of any of them must exceed the bound.
func TestNestingDepth_EveryRecursingConstructCounts(t *testing.T) {
	n := MaxNestingDepth + 1
	tests := map[string]string{
		"array":              deepArray(n),
		"object":             strings.Repeat("{a:", n) + "1" + strings.Repeat("}", n),
		"parens":             strings.Repeat("(", n) + "1" + strings.Repeat(")", n),
		"index":              "a" + strings.Repeat("[a", n) + strings.Repeat("]", n),
		"call":               strings.Repeat("f(", n) + "1" + strings.Repeat(")", n),
		"local":              strings.Repeat("local a = 1; ", n) + "a",
		"local binds":        strings.Repeat("local a = 1, b = 2; ", n) + "a",
		"assert":             strings.Repeat("assert true; ", n) + "1",
		"if":                 strings.Repeat("if a then 1 else ", n) + "1",
		"function":           strings.Repeat("function(x) ", n) + "1",
		"error":              strings.Repeat("error ", n) + "1",
		"import":             strings.Repeat("import ", n) + "'x'",
		"unary":              strings.Repeat("-", n) + "1",
		"spaced unary":       strings.Repeat("- ", n) + "1",
		"unary after binary": "1" + strings.Repeat("-", n+1) + "1",
	}
	for name, src := range tests {
		t.Run(name, func(t *testing.T) {
			if got := nestingDepth(src, MaxNestingDepth); got <= MaxNestingDepth {
				t.Errorf("nestingDepth = %d, want more than %d", got, MaxNestingDepth)
			}
		})
	}
}

// Source right at the bound must still evaluate: the guard rejects only what
// lies past it, and go-jsonnet's later passes cope with that depth once
// MaxStack admits a value nested that far.
func TestEvaluateAnonymousSnippet_NestingAtTheBoundEvaluates(t *testing.T) {
	src := deepArray(MaxNestingDepth)
	if got := nestingDepth(src, MaxNestingDepth); got != MaxNestingDepth {
		t.Fatalf("nestingDepth = %d, want %d", got, MaxNestingDepth)
	}
	if _, err := EvaluateAnonymousSnippet(context.Background(), "edge", src, Options{MaxStack: 4 * MaxNestingDepth}); err != nil {
		t.Fatalf("source nested exactly %d levels deep: unexpected error: %v", MaxNestingDepth, err)
	}
}

func TestEvaluateAnonymousSnippet_NestingPastTheBoundIsRefused(t *testing.T) {
	_, err := EvaluateAnonymousSnippet(context.Background(), "deep", deepArray(MaxNestingDepth+1), Options{})
	if !errors.Is(err, ErrNestingTooDeep) {
		t.Fatalf("got %v, want ErrNestingTooDeep", err)
	}
}

func TestEvaluate_CodeBindingsPastTheBoundAreRefused(t *testing.T) {
	deep := deepArray(MaxNestingDepth + 1)
	for name, opts := range map[string]Options{
		"ext-code": {ExtCode: map[string]string{"v": deep}},
		"tla-code": {TLACode: map[string]string{"v": deep}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := EvaluateAnonymousSnippet(context.Background(), "deep", `1`, opts)
			if !errors.Is(err, ErrNestingTooDeep) {
				t.Errorf("EvaluateAnonymousSnippet: got %v, want ErrNestingTooDeep", err)
			}
			_, err = EvaluateFile(context.Background(), "unused.jsonnet", opts)
			if !errors.Is(err, ErrNestingTooDeep) {
				t.Errorf("EvaluateFile: got %v, want ErrNestingTooDeep", err)
			}
		})
	}
}

func TestEvaluateAnonymousSnippet_ImportPastTheBoundIsRefused(t *testing.T) {
	_, err := EvaluateAnonymousSnippet(context.Background(), "main", `import "lib/deep.libsonnet"`, Options{
		Importer: &InMemoryImporter{Libraries: map[string]Library{
			"lib": {Files: map[string]string{"deep.libsonnet": deepArray(MaxNestingDepth + 1)}},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), ErrNestingTooDeep.Error()) {
		t.Fatalf("got %v, want an error reporting %v", err, ErrNestingTooDeep)
	}
}

// The repository's own Jsonnet — examples, dashboards and test fixtures —
// stays far below the bound, so the guard refuses none of it.
func TestNestingDepth_RepositoryJsonnetStaysFarBelowTheBound(t *testing.T) {
	root := filepath.Join("..", "..")
	checked := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".claude", "node_modules", "themes", "public":
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".jsonnet", ".libsonnet":
		default:
			return nil
		}
		b, err := os.ReadFile(path) // #nosec G304 -- walks this repository's own tree.
		if err != nil {
			return err
		}
		checked++
		if got := nestingDepth(string(b), MaxNestingDepth); got > 100 {
			t.Errorf("%s: nestingDepth = %d, want at most 100", path, got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no Jsonnet files to check")
	}
}
