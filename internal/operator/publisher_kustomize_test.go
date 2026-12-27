/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package operator

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	fluxkustomize "github.com/fluxcd/pkg/kustomize"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/metio/jaas/internal/storage"
)

const (
	configMapA = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a","namespace":"default"},"data":{"k":"1"}}`
	configMapB = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"b","namespace":"default"},"data":{"k":"2"}}`
)

// extractArtifact unpacks the stored tarball of revision into a fresh
// directory, the way a Flux consumer does before it builds the content.
func extractArtifact(t *testing.T, store storage.Backend, namespace, name, revision string) string {
	t.Helper()
	// SecureBuild refuses paths that leave the root through a symlink, and
	// macOS serves the temp directory from behind one.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	body, err := store.Open(context.Background(), namespace, name, revision)
	if err != nil {
		t.Fatalf("Open %s: %v", revision, err)
	}
	defer func() { _ = body.Close() }()
	gz, err := gzip.NewReader(body)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	for tr := tar.NewReader(gz); ; {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return dir
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %s: %v", hdr.Name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(hdr.Name)), content, 0o600); err != nil {
			t.Fatalf("write %s: %v", hdr.Name, err)
		}
	}
}

// buildAsKustomizeController publishes rendered and runs the artifact through
// the generator and build that kustomize-controller applies to a source. It
// returns the number of objects the build yields.
func buildAsKustomizeController(t *testing.T, rendered string) (int, error) {
	t.Helper()
	p := newTestPublisher(t, nil)
	snip := sampleSnippet()
	res, err := p.Publish(context.Background(), newPublisherClient(t), snip, rendered, nil, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	dir := extractArtifact(t, p.Store, snip.Namespace, snip.Name, res.Revision)

	kustomization := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata":   map[string]any{"name": "consumer", "namespace": "default"},
		"spec":       map[string]any{},
	}}
	if _, err := fluxkustomize.NewGenerator(dir, kustomization).WriteFile(dir); err != nil {
		return 0, err
	}
	built, err := fluxkustomize.SecureBuild(dir, dir, false)
	if err != nil {
		return 0, err
	}
	return built.Size(), nil
}

// A Flux Kustomization that names the published ExternalArtifact applies every
// object of a rendered v1 List.
func TestPublish_RenderedArtifact_KustomizationAppliesManifests(t *testing.T) {
	got, err := buildAsKustomizeController(t,
		`{"apiVersion":"v1","kind":"List","items":[`+configMapA+`,`+configMapB+`]}`)
	if err != nil {
		t.Fatalf("kustomize build: %v", err)
	}
	if got != 2 {
		t.Errorf("a Kustomization would apply %d objects, want 2", got)
	}
}

// The documented shape rule: one object or a v1 List applies, an empty array
// applies nothing, and a bare array of objects or a non-manifest fails.
func TestPublish_RenderedArtifact_KustomizationShapes(t *testing.T) {
	cases := map[string]struct {
		rendered string
		want     int
		wantErr  bool
	}{
		"single object":         {rendered: configMapA, want: 1},
		"empty array":           {rendered: `[]`, want: 0},
		"bare array of objects": {rendered: `[` + configMapA + `,` + configMapB + `]`, wantErr: true},
		"object without a kind": {rendered: `{"title":"dashboard","panels":[]}`, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := buildAsKustomizeController(t, tc.rendered)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("kustomize build succeeded with %d objects, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("kustomize build: %v", err)
			}
			if got != tc.want {
				t.Errorf("a Kustomization would apply %d objects, want %d", got, tc.want)
			}
		})
	}
}
