/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/metio/jaas/internal/handler"
	"github.com/metio/jaas/internal/operator"
	"github.com/metio/jaas/internal/opstate"
	"github.com/metio/jaas/internal/storage"
)

// docsPage is one Markdown file of the user-facing documentation.
type docsPage struct {
	path string
	text string
}

// line returns the 1-based line number of a byte offset into the page.
func (p docsPage) line(offset int) int {
	return 1 + strings.Count(p.text[:offset], "\n")
}

// docsCorpus reads every Markdown page a user may follow: the website, the
// runbooks, the README and the agent skill.
func docsCorpus(t *testing.T) []docsPage {
	t.Helper()
	paths := []string{"README.md"}
	for _, root := range []string{"docs/content", "docs/runbooks", "skills"} {
		before := len(paths)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && filepath.Ext(path) == ".md" {
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
		if len(paths) == before {
			t.Fatalf("no Markdown page found under %s", root)
		}
	}
	pages := make([]docsPage, 0, len(paths))
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		pages = append(pages, docsPage{path: path, text: string(content)})
	}
	return pages
}

// probeStatuses drives every management handler through each of its states and
// returns the values its body carries in the status field.
func probeStatuses(t *testing.T) []string {
	t.Helper()
	fresh := &handler.HealthState{}
	serving := &handler.HealthState{}
	serving.MarkStarted()
	serving.SetReady(true)
	down := opstate.New()
	down.MarkUnavailable("apiserver unreachable")

	var statuses []string
	for _, probe := range []http.HandlerFunc{
		handler.StartupHandler(fresh),
		handler.StartupHandler(serving),
		handler.ReadinessHandler(fresh),
		handler.ReadinessHandler(serving),
		handler.LivenessHandler(),
		handler.OperatorHandler(nil),
		handler.OperatorHandler(down),
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			rec := httptest.NewRecorder()
			probe(rec, httptest.NewRequest(method, "/", nil))
			var body struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("probe body %q is not JSON: %v", rec.Body.String(), err)
			}
			if !slices.Contains(statuses, body.Status) {
				statuses = append(statuses, body.Status)
			}
		}
	}
	return statuses
}

func TestDocs_ProbeBodiesMatchHandlers(t *testing.T) {
	allowed := probeStatuses(t)
	probeBody := regexp.MustCompile(`\{"status":\s*"([A-Za-z_ ]+)"`)
	found := 0
	for _, page := range docsCorpus(t) {
		for _, m := range probeBody.FindAllStringSubmatchIndex(page.text, -1) {
			found++
			if status := page.text[m[2]:m[3]]; !slices.Contains(allowed, status) {
				t.Errorf("%s:%d: probe body status %q is never sent; the handlers send %q",
					page.path, page.line(m[0]), status, allowed)
			}
		}
	}
	if found == 0 {
		t.Error("no probe body found in the docs; the pattern matches nothing")
	}
}

func TestDocs_ArtifactFilenamesMatchRevisionFilename(t *testing.T) {
	want := storage.RevisionFilename("sha256:<hex>")
	placeholder := regexp.MustCompile(`[A-Za-z0-9_:-]*<[^<>]+>\.tar\.gz`)
	found := 0
	for _, page := range docsCorpus(t) {
		for _, m := range placeholder.FindAllStringIndex(page.text, -1) {
			found++
			if name := page.text[m[0]:m[1]]; !strings.HasSuffix(name, want) {
				t.Errorf("%s:%d: artifact file name %q, want %q", page.path, page.line(m[0]), name, want)
			}
		}
	}
	if found == 0 {
		t.Error("no artifact file name found in the docs; the pattern matches nothing")
	}
}

func TestDocs_ReconcileTotalSelectorsUseRealLabelValues(t *testing.T) {
	allowed := map[string][]string{
		"status": {string(metav1.ConditionTrue), string(metav1.ConditionFalse)},
		"reason": operator.AllReasons,
	}
	selector := regexp.MustCompile(`jaas_snippet_reconcile_total\{([^}]*)\}`)
	matcher := regexp.MustCompile(`(\w+)\s*(=~|!~|!=|=)\s*"([^"]*)"`)
	found := 0
	for _, page := range docsCorpus(t) {
		for _, s := range selector.FindAllStringSubmatchIndex(page.text, -1) {
			for _, m := range matcher.FindAllStringSubmatch(page.text[s[2]:s[3]], -1) {
				label, op, value := m[1], m[2], m[3]
				known, checked := allowed[label]
				if !checked {
					continue
				}
				found++
				values := []string{value}
				if strings.HasSuffix(op, "~") {
					values = strings.Split(value, "|")
				}
				for _, v := range values {
					if !slices.Contains(known, v) {
						t.Errorf("%s:%d: jaas_snippet_reconcile_total never carries %s=%q; it carries %q",
							page.path, page.line(s[0]), label, v, known)
					}
				}
			}
		}
	}
	if found == 0 {
		t.Error("no jaas_snippet_reconcile_total selector found in the docs; the pattern matches nothing")
	}
}

// The Flux CLI has no reconcile subcommand for a JaaS kind; the annotation is
// the only trigger.
func TestDocs_NoFluxReconcileForJaaSKinds(t *testing.T) {
	command := regexp.MustCompile(`(?i)flux\s+reconcile\b.*\bjsonnet(snippet|library)\b`)
	for _, page := range docsCorpus(t) {
		for _, m := range command.FindAllStringIndex(page.text, -1) {
			t.Errorf("%s:%d: the Flux CLI cannot run %q", page.path, page.line(m[0]), page.text[m[0]:m[1]])
		}
	}
}
