/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package sources

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	jaasv1 "github.com/metio/jaas/api/v1"
)

// loadExampleSnippets decodes every JsonnetSnippet document of a manifest file.
func loadExampleSnippets(t *testing.T, path string) []jaasv1.JsonnetSnippet {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var snippets []jaasv1.JsonnetSnippet
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return snippets
		}
		if err != nil {
			t.Fatalf("split %s: %v", path, err)
		}
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			t.Fatalf("decode type of a document in %s: %v", path, err)
		}
		if meta.Kind != "JsonnetSnippet" {
			continue
		}
		var snip jaasv1.JsonnetSnippet
		if err := yaml.Unmarshal(doc, &snip); err != nil {
			t.Fatalf("decode JsonnetSnippet in %s: %v", path, err)
		}
		snippets = append(snippets, snip)
	}
}

// TestExamples_EntryFileResolvesUnderSourceRefPath runs the repository layout
// the documentation prescribes for each example through the real extraction and
// requires the snippet's entry file in the result. Extraction strips
// sourceRef.path, so an entryFile that repeats the prefix resolves to nothing.
func TestExamples_EntryFileResolvesUnderSourceRefPath(t *testing.T) {
	layouts := map[string][]string{
		"../../examples/full-stack/03-jsonnetsnippet.yaml": {
			"dashboards/api-latency.jsonnet",
			"dashboards/error-rate.jsonnet",
		},
		"../../examples/operator/source-gitrepository.yaml": {
			"dashboards/api-latency.jsonnet",
			"dashboards/error-budget.jsonnet",
			"dashboards/lib/panels.libsonnet",
		},
	}

	for path, layout := range layouts {
		t.Run(filepath.Base(path), func(t *testing.T) {
			files := make(map[string]string, len(layout))
			for _, name := range layout {
				files[name] = "{}"
			}
			tgz := buildTarGz(t, files)

			checked := 0
			for _, snip := range loadExampleSnippets(t, path) {
				if snip.Spec.SourceRef == nil {
					continue
				}
				checked++
				extracted, err := extractTarball(bytes.NewReader(tgz), snip.Spec.SourceRef.Path, 0)
				if err != nil {
					t.Fatalf("snippet %s: extract with path %q: %v", snip.Name, snip.Spec.SourceRef.Path, err)
				}
				entry := snip.Spec.EntryFile
				if entry == "" {
					entry = "main.jsonnet"
				}
				if _, ok := extracted[entry]; !ok {
					t.Errorf("snippet %s: entryFile %q not in %v", snip.Name, entry, slices.Sorted(maps.Keys(extracted)))
				}
			}
			if checked == 0 {
				t.Errorf("%s holds no JsonnetSnippet with a sourceRef", path)
			}
		})
	}

	// An example that narrows its source needs a layout above, or its
	// entryFile goes unchecked.
	manifests, err := filepath.Glob("../../examples/*/*.yaml")
	if err != nil {
		t.Fatalf("glob examples: %v", err)
	}
	for _, manifest := range manifests {
		if _, ok := layouts[filepath.ToSlash(manifest)]; ok {
			continue
		}
		for _, snip := range loadExampleSnippets(t, manifest) {
			if snip.Spec.SourceRef != nil && snip.Spec.SourceRef.Path != "" {
				t.Errorf("%s: snippet %s sets sourceRef.path but has no repository layout in this test", manifest, snip.Name)
			}
		}
	}
}
