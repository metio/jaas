/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package snippetroute_test

import (
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/metio/jaas/internal/snippetroute"
)

func TestName(t *testing.T) {
	tests := map[string]string{
		"dir/foo.jsonnet":      "dir/foo.jsonnet",
		"/etc/jaas/a.jsonnet":  "etc/jaas/a.jsonnet",
		"//etc/jaas/a.jsonnet": "etc/jaas/a.jsonnet",
		"./rel.jsonnet":        "rel.jsonnet",
		"a//b.jsonnet":         "a/b.jsonnet",
		"./x/../y.jsonnet":     "y.jsonnet",
		"../x.jsonnet":         "../x.jsonnet",
		"":                     ".",
		".":                    ".",
		"./":                   ".",
		"..":                   "..",
		"/":                    "",
		"/..":                  "",
	}
	for value, want := range tests {
		t.Run(value, func(t *testing.T) {
			if got := snippetroute.Name(value); got != want {
				t.Errorf("Name(%q) = %q, want %q", value, got, want)
			}
		})
	}
}

func TestName_WindowsSeparators(t *testing.T) {
	if filepath.Separator != '\\' {
		t.Skip("a backslash is an ordinary filename byte on this platform")
	}
	if got, want := snippetroute.Name(`C:\snips\a.jsonnet`), "C:/snips/a.jsonnet"; got != want {
		t.Errorf("Name = %q, want %q", got, want)
	}
}

func TestName_IdempotentAndUnrooted(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		value := rapid.OneOf(
			rapid.String(),
			rapid.StringMatching(`[./ab]{0,12}`),
		).Draw(t, "value")
		name := snippetroute.Name(value)
		// "" is the route of a value that names no file, which flag validation
		// rejects; path.Clean turns it into ".".
		if again := snippetroute.Name(name); name != "" && again != name {
			t.Fatalf("Name(%q) = %q, but Name of that is %q", value, name, again)
		}
		if strings.HasPrefix(name, "/") {
			t.Fatalf("Name(%q) = %q starts with a slash", value, name)
		}
	})
}
