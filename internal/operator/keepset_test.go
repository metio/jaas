/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package operator

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	jaasv1 "github.com/metio/jaas/api/v1"
)

func publisherTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(publisherScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(
			&jaasv1.JsonnetSnippet{},
			func() client.Object {
				u := &unstructured.Unstructured{}
				u.SetGroupVersionKind(externalArtifactGVK)
				return u
			}(),
		).
		Build()
}

func assertStored(t *testing.T, p *Publisher, key types.NamespacedName, revision string) {
	t.Helper()
	rc, err := p.Store.Open(context.Background(), key.Namespace, key.Name, revision)
	if err != nil {
		t.Fatalf("revision %s pruned from storage: %v", revision, err)
	}
	_ = rc.Close()
}

// editSpec applies mutate to the stored snippet and bumps its generation,
// standing in for the apiserver's generation bump on a spec edit.
func editSpec(t *testing.T, c client.Client, key types.NamespacedName, mutate func(*jaasv1.JsonnetSnippet)) {
	t.Helper()
	got := refetch(t, c, key)
	mutate(got)
	got.Generation++
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatalf("update: %v", err)
	}
}

// In source mode the artifact is addressed by the source-tree hash. Every
// revision status.history lists must stay in storage across a steady
// republish, including the oldest one of a full history.
func TestReconcile_SourceOutputKeepsEveryHistoryRevision(t *testing.T) {
	snip := sampleSnippet()
	snip.Finalizers = []string{FinalizerName}
	snip.Spec.Output = jaasv1.OutputSource
	snip.Spec.History = 2
	c := publisherTestClient(t, snip)
	r := newReconciler(t, c)
	r.Publisher = newTestPublisher(t, c)
	key := types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace}

	runReconcile(t, r, key)
	revA := refetch(t, c, key).Status.Revision

	editSpec(t, c, key, func(s *jaasv1.JsonnetSnippet) {
		s.Spec.Files = map[string]string{"main.jsonnet": `{ ok: false }`}
	})
	runReconcile(t, r, key)
	revB := refetch(t, c, key).Status.Revision
	if revA == revB {
		t.Fatalf("revision did not move: %s", revA)
	}

	runReconcile(t, r, key)

	got := refetch(t, c, key)
	if len(got.Status.History) != 2 {
		t.Fatalf("status.history = %v, want 2 entries", got.Status.History)
	}
	for _, h := range got.Status.History {
		assertStored(t, r.Publisher, key, h.Revision)
	}
}

// A suspend that lands between Publish and markSynced leaves the published
// revision out of status.history. The suspended prune must keep it, since
// the ExternalArtifact still sends consumers to it.
func TestReconcile_SuspendKeepsRevisionTheExternalArtifactAdvertises(t *testing.T) {
	snip := sampleSnippet()
	snip.Finalizers = []string{FinalizerName}
	c := publisherTestClient(t, snip)
	r := newReconciler(t, c)
	r.Publisher = newTestPublisher(t, c)
	key := types.NamespacedName{Name: snip.Name, Namespace: snip.Namespace}

	runReconcile(t, r, key)

	// Publish B without the status write markSynced would have made.
	current := refetch(t, c, key)
	current.Spec.Files = map[string]string{"main.jsonnet": `{ ok: false }`}
	pr, err := r.Publisher.Publish(context.Background(), c, current, `{"ok":false}`, current.Spec.Files,
		buildKeepRevisions(sha256ContentHash(`{"ok":false}`), current.Status.History, current.Spec.History))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	editSpec(t, c, key, func(s *jaasv1.JsonnetSnippet) { s.Spec.Suspend = true })
	runReconcile(t, r, key)

	assertStored(t, r.Publisher, key, pr.Revision)
}
