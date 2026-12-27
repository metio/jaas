// SPDX-FileCopyrightText: The jaas Authors
// SPDX-License-Identifier: 0BSD

package cliflags_test

import (
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/metio/jaas/internal/cliflags"
)

// validFlags registers the flag set and parses no arguments, so every field
// holds its (valid) default. Tests then mutate a single field to an invalid
// value to pin one rejection at a time.
func validFlags(t *testing.T) *cliflags.Flags {
	t.Helper()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	f := cliflags.Register(fs, func() int { return 16 })
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse defaults: %v", err)
	}
	return f
}

func TestFlags_Validate_AcceptsDefaults(t *testing.T) {
	if err := validFlags(t).Validate(); err != nil {
		t.Fatalf("defaults should validate, got %v", err)
	}
}

// Zero is a documented, valid value for the caps (disable / use the engine
// default) and for the timeouts — only negatives are rejected.
func TestFlags_Validate_AcceptsZeroCapsAndTimeouts(t *testing.T) {
	f := validFlags(t)
	*f.MaxStack = 0
	*f.MaxConcurrentEvals = 0
	*f.RerenderBurst = 0
	*f.MaxArtifactBytes = 0
	*f.EvaluationTimeout = 0
	*f.ShutdownDelay = 0
	if err := f.Validate(); err != nil {
		t.Fatalf("zero caps/timeouts should validate, got %v", err)
	}
}

// "0" disables the metrics endpoint and a malformed --mcp-bind-address is
// ignored while MCP is disabled — both must validate.
func TestFlags_Validate_AcceptsDisabledMetricsAndIgnoredMCPAddr(t *testing.T) {
	f := validFlags(t)
	*f.MetricsBindAddress = "0"
	*f.MCPBindAddress = "" // not validated while --enable-mcp is false
	if err := f.Validate(); err != nil {
		t.Fatalf("metrics=0 + disabled-mcp empty addr should validate, got %v", err)
	}
}

func TestFlags_Validate_RejectsInvalid(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*cliflags.Flags)
	}{
		{"negative max-stack", func(f *cliflags.Flags) { *f.MaxStack = -1 }},
		{"negative max-concurrent-evals", func(f *cliflags.Flags) { *f.MaxConcurrentEvals = -1 }},
		{"negative rerender-burst", func(f *cliflags.Flags) { *f.RerenderBurst = -1 }},
		{"negative max-artifact-bytes", func(f *cliflags.Flags) { *f.MaxArtifactBytes = -1 }},
		{"port zero", func(f *cliflags.Flags) { *f.Port = "0" }},
		{"port too large", func(f *cliflags.Flags) { *f.Port = "70000" }},
		{"port non-numeric", func(f *cliflags.Flags) { *f.Port = "http" }},
		{"management-port out of range", func(f *cliflags.Flags) { *f.ManagementPort = "99999" }},
		{"storage-port negative", func(f *cliflags.Flags) { *f.StoragePort = "-1" }},
		{"webhook-port zero", func(f *cliflags.Flags) { *f.WebhookPort = 0 }},
		{"webhook-port too large", func(f *cliflags.Flags) { *f.WebhookPort = 70000 }},
		{"negative evaluation-timeout", func(f *cliflags.Flags) { *f.EvaluationTimeout = -time.Second }},
		{"negative shutdown-delay", func(f *cliflags.Flags) { *f.ShutdownDelay = -time.Second }},
		{"negative webhook-cert-validity", func(f *cliflags.Flags) { *f.WebhookCertValidity = -time.Hour }},
		{"webhook-cert-validity 30s", func(f *cliflags.Flags) { *f.WebhookCertValidity = 30 * time.Second }},
		{"webhook-cert-validity 1m", func(f *cliflags.Flags) { *f.WebhookCertValidity = time.Minute }},
		{"webhook-cert-validity just below the minimum", func(f *cliflags.Flags) {
			*f.WebhookCertValidity = cliflags.MinWebhookCertValidity - time.Nanosecond
		}},
		{"self-signed webhook without a config name", func(f *cliflags.Flags) {
			*f.EnableFluxIntegration = true
			*f.EnableWebhook = true
			*f.WebhookCertMode = "self-signed"
		}},
		// An endpoint path with a space / brace / slash would panic net/http's
		// pattern parser at bind time; empty registers a dead route. Validate
		// must reject all of these as a clean exit-2 flag error instead.
		{"endpoint-path with space", func(f *cliflags.Flags) { *f.JsonnetEndpointPath = "a b" }},
		{"endpoint-path with brace", func(f *cliflags.Flags) { *f.JsonnetEndpointPath = "a{x}" }},
		{"endpoint-path with slash", func(f *cliflags.Flags) { *f.JsonnetEndpointPath = "a/b" }},
		{"endpoint-path empty", func(f *cliflags.Flags) { *f.JsonnetEndpointPath = "" }},
		// Empty --metrics-bind-address maps to controller-runtime's :8080
		// default, colliding with the jsonnet HTTP server — reject it rather
		// than crash at bind time. "0" (disable) is accepted, see below.
		{"metrics-bind-address empty", func(f *cliflags.Flags) { *f.MetricsBindAddress = "" }},
		{"metrics-bind-address missing colon", func(f *cliflags.Flags) { *f.MetricsBindAddress = "8083" }},
		{"metrics-bind-address port out of range", func(f *cliflags.Flags) { *f.MetricsBindAddress = ":70000" }},
		{"mcp-bind-address empty when enabled", func(f *cliflags.Flags) {
			*f.EnableMCP = true
			*f.MCPBindAddress = ""
		}},
		{"sample-ratio below zero", func(f *cliflags.Flags) { *f.TracingSampleRatio = -0.1 }},
		{"sample-ratio above one", func(f *cliflags.Flags) { *f.TracingSampleRatio = 2.0 }},
		{"log-level bogus", func(f *cliflags.Flags) { *f.LogLevel = "trace" }},
		{"log-format bogus", func(f *cliflags.Flags) { *f.LogFormat = "yaml" }},
		{"webhook-cert-mode bogus", func(f *cliflags.Flags) { *f.WebhookCertMode = "vault" }},
		{"storage-backend bogus", func(f *cliflags.Flags) { *f.StorageBackend = "gcs" }},
		{"snippet empty", func(f *cliflags.Flags) { *f.Snippets = []string{""} }},
		{"snippet dot", func(f *cliflags.Flags) { *f.Snippets = []string{"."} }},
		{"snippet parent", func(f *cliflags.Flags) { *f.Snippets = []string{".."} }},
		{"snippet root", func(f *cliflags.Flags) { *f.Snippets = []string{"/"} }},
		{"snippets absolute and relative share a route", func(f *cliflags.Flags) {
			*f.Snippets = []string{"/a.jsonnet", "a.jsonnet"}
		}},
		{"snippets dot-relative and relative share a route", func(f *cliflags.Flags) {
			*f.Snippets = []string{"./a.jsonnet", "b.jsonnet", "a.jsonnet"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := validFlags(t)
			tt.mutate(f)
			if err := f.Validate(); err == nil {
				t.Fatalf("%s: expected a validation error, got nil", tt.name)
			}
		})
	}
}

func TestFlags_Validate_AcceptsSnippets(t *testing.T) {
	tests := map[string][]string{
		"identical value twice": {"/a.jsonnet", "/a.jsonnet"},
		"parent-relative path":  {"../x.jsonnet"},
		"absolute path":         {"/etc/jaas/a.jsonnet"},
		"distinct routes":       {"/a.jsonnet", "./b.jsonnet", "../a.jsonnet"},
	}
	for name, snippets := range tests {
		t.Run(name, func(t *testing.T) {
			f := validFlags(t)
			*f.Snippets = snippets
			if err := f.Validate(); err != nil {
				t.Fatalf("snippets %q should validate, got %v", snippets, err)
			}
		})
	}
}

// The message has to name both values and the URL, since each value looks valid
// on its own.
func TestFlags_Validate_SnippetClashMessage(t *testing.T) {
	f := validFlags(t)
	*f.JsonnetEndpointPath = "render"
	*f.Snippets = []string{"/a.jsonnet", "a.jsonnet"}
	err := f.Validate()
	if err == nil {
		t.Fatal("expected a validation error, got nil")
	}
	want := `--snippet "/a.jsonnet" and "a.jsonnet" are both served at /render/a.jsonnet`
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
}

func TestFlags_Validate_AcceptsWebhookEdgeCases(t *testing.T) {
	enableWebhook := func(f *cliflags.Flags, mode, vwcName string) {
		*f.EnableFluxIntegration = true
		*f.EnableWebhook = true
		*f.WebhookCertMode = mode
		*f.WebhookVWCName = vwcName
	}
	tests := []struct {
		name   string
		mutate func(*cliflags.Flags)
	}{
		{"validity zero selects the default", func(f *cliflags.Flags) { *f.WebhookCertValidity = 0 }},
		{"validity at the minimum", func(f *cliflags.Flags) { *f.WebhookCertValidity = cliflags.MinWebhookCertValidity }},
		{"self-signed with a config name", func(f *cliflags.Flags) { enableWebhook(f, "self-signed", "v") }},
		{"cert-manager without a config name", func(f *cliflags.Flags) { enableWebhook(f, "cert-manager", "") }},
		{"self-signed with the webhook disabled", func(f *cliflags.Flags) {
			*f.EnableFluxIntegration = true
			*f.WebhookCertMode = "self-signed"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := validFlags(t)
			tt.mutate(f)
			if err := f.Validate(); err != nil {
				t.Fatalf("should validate, got %v", err)
			}
		})
	}
}

func TestValidateEvalLimits(t *testing.T) {
	tests := []struct {
		name     string
		maxStack int
		timeout  time.Duration
		want     string
	}{
		{"zero", 0, 0, ""},
		{"positive", 500, 5 * time.Second, ""},
		{"negative max-stack", -1, 0, "--max-stack must be >= 0, got -1"},
		{"negative evaluation-timeout", 0, -time.Second, "--evaluation-timeout must be >= 0, got -1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertError(t, cliflags.ValidateEvalLimits(tt.maxStack, tt.timeout), tt.want)
		})
	}
}

func TestValidateLogging(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error"} {
		for _, format := range []string{"json", "text"} {
			assertError(t, cliflags.ValidateLogging(level, format), "")
		}
	}
	assertError(t, cliflags.ValidateLogging("bogus", "json"), `--log-level must be one of [debug info warn error], got "bogus"`)
	assertError(t, cliflags.ValidateLogging("info", "yaml"), `--log-format must be one of [json text], got "yaml"`)
}

// assertError compares err's text to want, where an empty want means no error.
func assertError(t *testing.T, err error, want string) {
	t.Helper()
	got := ""
	if err != nil {
		got = err.Error()
	}
	if got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
}
