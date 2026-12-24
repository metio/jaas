// SPDX-FileCopyrightText: The jaas Authors
// SPDX-License-Identifier: 0BSD

package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	jaasv1 "github.com/metio/jaas/api/v1"
	"github.com/metio/jaas/internal/sources"
)

// recordingFetcher captures the ownerNs each Fetch call resolves against, so a
// test can pin which namespace a namespace-less sourceRef defaults to.
type recordingFetcher struct {
	result   *sources.Result
	err      error
	ownerNSs []string
}

func (s *recordingFetcher) Fetch(_ context.Context, _ client.Client, _ *jaasv1.SourceRef, ownerNs string) (*sources.Result, error) {
	s.ownerNSs = append(s.ownerNSs, ownerNs)
	return s.result, s.err
}

// A cross-namespace JsonnetLibrary whose own spec.sourceRef carries no
// namespace must resolve that source in the LIBRARY's namespace — the source
// lives beside the library, as the API docs state and the watch index assumes.
// Defaulting to the snippet's namespace would fetch a same-named source there,
// or nothing.
func TestReconcile_LibrarySourceRef_DefaultsToLibraryNamespace(t *testing.T) {
	lib := &jaasv1.JsonnetLibrary{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "libs-ns"},
		Spec: jaasv1.JsonnetLibrarySpec{
			SnippetSource: jaasv1.SnippetSource{
				// No namespace: defaults to the library's own (libs-ns).
				SourceRef: &jaasv1.SourceRef{Kind: "GitRepository", Name: "lib-source"},
			},
		},
	}
	snip := sampleSnippet() // lives in team-a
	snip.Finalizers = []string{FinalizerName}
	snip.Spec.Libraries = []jaasv1.LibraryRef{
		{Kind: "JsonnetLibrary", Name: "shared", Namespace: "libs-ns", ImportPath: "u"},
	}
	snip.Spec.Files = map[string]string{
		"main.jsonnet": `(import "u") + { wrap: true }`,
	}
	c := clientWithStatus(t, snip, lib)
	r := newReconciler(t, c)
	r.NoCrossNamespaceRefs = false // shared-library mode
	fetcher := &recordingFetcher{
		result: &sources.Result{
			Files: map[string]string{"main.libsonnet": `{ from: "fetched-lib" }`},
		},
	}
	r.Fetcher = fetcher

	runReconcile(t, r, types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace})
	assertReady(t, refetch(t, c, types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace}),
		metav1.ConditionTrue, ReasonSynced)

	if len(fetcher.ownerNSs) != 1 || fetcher.ownerNSs[0] != "libs-ns" {
		t.Fatalf("library sourceRef resolved against %v, want [libs-ns] (the library's namespace)", fetcher.ownerNSs)
	}
}

// A same-namespace library keeps resolving in that shared namespace — the two
// defaulting rules coincide and nothing changes for the common case.
func TestReconcile_LibrarySourceRef_SameNamespaceUnchanged(t *testing.T) {
	lib := &jaasv1.JsonnetLibrary{
		ObjectMeta: metav1.ObjectMeta{Name: "utils", Namespace: "team-a"},
		Spec: jaasv1.JsonnetLibrarySpec{
			SnippetSource: jaasv1.SnippetSource{
				SourceRef: &jaasv1.SourceRef{Kind: "GitRepository", Name: "lib-source"},
			},
		},
	}
	snip := sampleSnippet()
	snip.Finalizers = []string{FinalizerName}
	snip.Spec.Libraries = []jaasv1.LibraryRef{
		{Kind: "JsonnetLibrary", Name: "utils", ImportPath: "u"},
	}
	snip.Spec.Files = map[string]string{
		"main.jsonnet": `(import "u") + { wrap: true }`,
	}
	c := clientWithStatus(t, snip, lib)
	r := newReconciler(t, c)
	fetcher := &recordingFetcher{
		result: &sources.Result{
			Files: map[string]string{"main.libsonnet": `{ from: "fetched-lib" }`},
		},
	}
	r.Fetcher = fetcher

	runReconcile(t, r, types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace})
	assertReady(t, refetch(t, c, types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace}),
		metav1.ConditionTrue, ReasonSynced)
	if len(fetcher.ownerNSs) != 1 || fetcher.ownerNSs[0] != "team-a" {
		t.Fatalf("same-namespace library resolved against %v, want [team-a]", fetcher.ownerNSs)
	}
}

// The cycle walk must follow the same defaulting: a library's namespace-less
// ExternalArtifact sourceRef is an edge to the publishing snippet in the
// LIBRARY's namespace, or a chain through a shared library in another
// namespace escapes cycle detection while the fetch path loops.
func TestSnippetDependencies_LibrarySourceRefDefaultsToLibraryNamespace(t *testing.T) {
	lib := &jaasv1.JsonnetLibrary{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "libs-ns"},
		Spec: jaasv1.JsonnetLibrarySpec{
			SnippetSource: jaasv1.SnippetSource{
				// ExternalArtifact ref without a namespace → libs-ns.
				SourceRef: &jaasv1.SourceRef{Kind: "ExternalArtifact", Name: "publisher"},
			},
		},
	}
	snip := sampleSnippet() // team-a
	snip.Spec.Libraries = []jaasv1.LibraryRef{
		{Kind: "JsonnetLibrary", Name: "shared", Namespace: "libs-ns"},
	}
	c := clientWithStatus(t, snip, lib)

	deps, err := snippetDependencies(context.Background(), c, snip)
	if err != nil {
		t.Fatalf("snippetDependencies: %v", err)
	}
	want := types.NamespacedName{Namespace: "libs-ns", Name: "publisher"}
	found := false
	for _, d := range deps {
		if d == want {
			found = true
		}
		if d.Namespace == snip.Namespace && d.Name == "publisher" {
			t.Fatalf("dependency edge resolved in the SNIPPET's namespace %v — the fetch will read libs-ns", d)
		}
	}
	if !found {
		t.Fatalf("deps = %v, want an edge to %v", deps, want)
	}
}

// crossNamespaceLibraryFetch reconciles a team-a snippet importing a library
// whose sourceRef fetch fails with fetchErr, and returns the Ready condition and
// the reconcile's error.
func crossNamespaceLibraryFetch(t *testing.T, libNs string, libSource *jaasv1.SourceRef, fetchErr error) (*metav1.Condition, error) {
	t.Helper()
	lib := &jaasv1.JsonnetLibrary{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: libNs},
		Spec:       jaasv1.JsonnetLibrarySpec{SnippetSource: jaasv1.SnippetSource{SourceRef: libSource}},
	}
	snip := sampleSnippet()
	snip.Finalizers = []string{FinalizerName}
	snip.Spec.Libraries = []jaasv1.LibraryRef{{Kind: "JsonnetLibrary", Name: "shared", Namespace: libNs, ImportPath: "u"}}
	c := clientWithStatus(t, snip, lib)
	r := newReconciler(t, c)
	r.Fetcher = &recordingFetcher{err: fetchErr}
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace},
	})
	return readyCondition(t, c, snip), err
}

func digestMismatch() error {
	return fmt.Errorf("artifact from http://source-controller.flux-system.svc/gitrepository/libs-ns/lib-source/abc.tar.gz: expected sha256:aaaa, computed sha256:bbbb: %w", sources.ErrDigestMismatch)
}

func assertNoLeak(t *testing.T, msg string, leaks ...string) {
	t.Helper()
	for _, leak := range leaks {
		if strings.Contains(msg, leak) {
			t.Errorf("message %q leaks %q", msg, leak)
		}
	}
}

// A library reached in another namespace fails its fetch for a reason that
// describes that namespace; the snippet's status carries the scrubbed library
// message and the reason code alone.
func TestReconcile_CrossNamespaceLibrarySourceFailure_ScrubsMessage(t *testing.T) {
	cond, err := crossNamespaceLibraryFetch(t, "libs-ns",
		&jaasv1.SourceRef{Kind: "GitRepository", Name: "lib-source"}, digestMismatch())
	if err != nil {
		t.Fatalf("got %v, want nil for a non-transient failure", err)
	}
	if cond.Reason != ReasonSourceFetchFailed {
		t.Errorf("Reason = %q, want %q", cond.Reason, ReasonSourceFetchFailed)
	}
	if !strings.Contains(cond.Message, `cross-namespace JsonnetLibrary "shared"`) {
		t.Errorf("message %q, want the scrubbed library message", cond.Message)
	}
	assertNoLeak(t, cond.Message, "source-controller", "sha256:aaaa", "sha256:bbbb")
}

// The transient variant: scrubbed status, and the error keeps its sentinel.
func TestReconcile_CrossNamespaceLibrarySourceTransient_ScrubsMessage(t *testing.T) {
	cond, err := crossNamespaceLibraryFetch(t, "libs-ns",
		&jaasv1.SourceRef{Kind: "GitRepository", Name: "lib-source"},
		fmt.Errorf("GitRepository libs-ns/lib-source: revision abc pending: %w", sources.ErrSourceNotReady))
	if !errors.Is(err, sources.ErrSourceNotReady) {
		t.Fatalf("got %v, want ErrSourceNotReady to propagate for backoff", err)
	}
	if cond.Reason != ReasonSourceNotReady {
		t.Errorf("Reason = %q, want %q", cond.Reason, ReasonSourceNotReady)
	}
	if !strings.Contains(cond.Message, `cross-namespace JsonnetLibrary "shared"`) {
		t.Errorf("message %q, want the scrubbed library message", cond.Message)
	}
	assertNoLeak(t, cond.Message, "revision abc", "lib-source")
}

// A library whose sourceRef names a third namespace must not reveal it.
func TestReconcile_CrossNamespaceLibraryThirdNamespace_ScrubsMessage(t *testing.T) {
	cond, _ := crossNamespaceLibraryFetch(t, "libs-ns",
		&jaasv1.SourceRef{Kind: "GitRepository", Name: "lib-source", Namespace: "third-ns"}, digestMismatch())
	assertNoLeak(t, cond.Message, "third-ns", "lib-source")
}

// A library in the snippet's own namespace keeps the verbatim message.
func TestReconcile_SameNamespaceLibrarySourceFailure_Verbatim(t *testing.T) {
	cond, err := crossNamespaceLibraryFetch(t, "team-a",
		&jaasv1.SourceRef{Kind: "GitRepository", Name: "lib-source"}, digestMismatch())
	if err != nil {
		t.Fatalf("got %v, want nil", err)
	}
	if !strings.HasPrefix(cond.Message, `JsonnetLibrary "shared" in "team-a": `) || !strings.Contains(cond.Message, "sha256:aaaa") {
		t.Errorf("message %q, want the verbatim library failure", cond.Message)
	}
}
