/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/metio/jaas/internal/eval"
)

// deepSource nests far enough to exhaust Go's goroutine stack inside
// go-jsonnet's parser, yet stays under maxSourceBytes, so it reaches the
// evaluator rather than the size cap. Unguarded, it ends the test process with
// "fatal error: stack overflow".
var deepSource = strings.Repeat("[", 400_000) + strings.Repeat("]", 400_000)

func TestValidateHandler_DeeplyNestedSourceIsInvalidNotACrash(t *testing.T) {
	if len(deepSource) > maxSourceBytes {
		t.Fatalf("deepSource is %d bytes, over the %d byte cap it must slip under", len(deepSource), maxSourceBytes)
	}
	res, out, err := Config{}.validateHandler(context.Background(), nil, renderInput{Source: deepSource})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if res != nil && res.IsError {
		t.Fatalf("unexpected tool error: %s", textContent(t, res))
	}
	if out.Valid {
		t.Fatal("Valid = true for source nested past the bound")
	}
	if !strings.Contains(out.Error, eval.ErrNestingTooDeep.Error()) {
		t.Fatalf("Error = %q, want it to report %q", out.Error, eval.ErrNestingTooDeep)
	}
}

func TestRenderHandler_DeeplyNestedCodeBindingIsAToolError(t *testing.T) {
	res, _, err := Config{}.renderHandler(context.Background(), nil, renderInput{
		Source:  `function(v) v`,
		TlaCode: map[string]string{"v": deepSource},
	})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if res == nil || !res.IsError {
		t.Fatal("expected a tool error for a code binding nested past the bound")
	}
	if got := textContent(t, res); !strings.Contains(got, eval.ErrNestingTooDeep.Error()) {
		t.Fatalf("tool error %q, want it to report %q", got, eval.ErrNestingTooDeep)
	}
}

func TestEvalTools_OversizedCallIsAToolError(t *testing.T) {
	big := strings.Repeat(" ", maxSourceBytes/2)
	tests := map[string]renderInput{
		"source":         {Source: strings.Repeat(" ", maxSourceBytes) + "1"},
		"source+tlaCode": {Source: big + "function(v) v", TlaCode: map[string]string{"v": big + "1"}},
		"source+extCode": {Source: big + `std.extVar("v")`, ExtCode: map[string]string{"v": big + "1"}},
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			res, _, err := Config{}.renderHandler(context.Background(), nil, in)
			if err != nil {
				t.Fatalf("render: unexpected Go error: %v", err)
			}
			if res == nil || !res.IsError || !strings.Contains(textContent(t, res), "limit is") {
				t.Fatalf("render: want a size-limit tool error, got %+v", res)
			}
			res, out, err := Config{}.validateHandler(context.Background(), nil, in)
			if err != nil {
				t.Fatalf("validate: unexpected Go error: %v", err)
			}
			if res == nil || !res.IsError || !strings.Contains(textContent(t, res), "limit is") {
				t.Fatalf("validate: want a size-limit tool error, got %+v (out=%+v)", res, out)
			}
		})
	}
}

func TestEvalTools_CallAtTheSizeCapEvaluates(t *testing.T) {
	src := strings.Repeat(" ", maxSourceBytes-1) + "1"
	res, out, err := Config{}.renderHandler(context.Background(), nil, renderInput{Source: src})
	if err != nil {
		t.Fatalf("unexpected Go error: %v", err)
	}
	if res != nil && res.IsError {
		t.Fatalf("unexpected tool error: %s", textContent(t, res))
	}
	if strings.TrimSpace(out.JSON) != "1" {
		t.Fatalf("JSON = %q, want 1", out.JSON)
	}
}
