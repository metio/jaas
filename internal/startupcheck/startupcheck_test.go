/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package startupcheck

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var snippetGVK = schema.GroupVersionKind{Group: "jaas.metio.wtf", Version: "v1", Kind: "JsonnetSnippet"}

func target() Target {
	return Target{GVK: snippetGVK, Group: "jaas.metio.wtf", Resource: "jsonnetsnippets"}
}

// mapperWith builds a RESTMapper that resolves only the listed GVKs; anything
// else returns a no-match error, standing in for an uninstalled CRD.
func mapperWith(gvks ...schema.GroupVersionKind) apimeta.RESTMapper {
	m := apimeta.NewDefaultRESTMapper(nil)
	for _, gvk := range gvks {
		m.Add(gvk, apimeta.RESTScopeNamespace)
	}
	return m
}

type fakeReviewer struct {
	allowed bool
	err     error
}

func (f fakeReviewer) Create(_ context.Context, sar *authorizationv1.SelfSubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SelfSubjectAccessReview, error) {
	if f.err != nil {
		return nil, f.err
	}
	sar.Status.Allowed = f.allowed
	return sar, nil
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name        string
		mapper      apimeta.RESTMapper
		reviewer    AccessReviewer
		wantProblem bool
		wantReason  string
	}{
		{
			name:     "crd present and permitted",
			mapper:   mapperWith(snippetGVK),
			reviewer: fakeReviewer{allowed: true},
		},
		{
			name:        "crd not installed",
			mapper:      mapperWith(), // resolves nothing
			reviewer:    fakeReviewer{allowed: true},
			wantProblem: true,
			wantReason:  "CRD is not installed",
		},
		{
			name:        "rbac forbidden",
			mapper:      mapperWith(snippetGVK),
			reviewer:    fakeReviewer{allowed: false},
			wantProblem: true,
			wantReason:  "operator ServiceAccount may not list it — grant list+watch in the operator ClusterRole",
		},
		{
			name:        "access review errors",
			mapper:      mapperWith(snippetGVK),
			reviewer:    fakeReviewer{err: errors.New("boom")},
			wantProblem: true,
			wantReason:  "cannot check RBAC (list): boom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Checker{Mapper: tt.mapper, Review: tt.reviewer, Logger: slog.Default()}
			problems := c.Check(context.Background(), []Target{target()})
			if !tt.wantProblem {
				if len(problems) != 0 {
					t.Fatalf("want no problems, got %v", problems)
				}
				return
			}
			if len(problems) != 1 {
				t.Fatalf("want 1 problem, got %d: %v", len(problems), problems)
			}
			if problems[0].Reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", problems[0].Reason, tt.wantReason)
			}
		})
	}
}

// TestLogUntilReady_ReturnsWhenSatisfied proves the loop exits (does not block)
// once prerequisites are met.
func TestLogUntilReady_ReturnsWhenSatisfied(t *testing.T) {
	c := &Checker{Mapper: mapperWith(snippetGVK), Review: fakeReviewer{allowed: true}, Logger: slog.Default()}
	done := make(chan struct{})
	go func() {
		c.LogUntilReady(context.Background(), []Target{target()}, time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("LogUntilReady did not return when prerequisites were satisfied")
	}
}

// TestLogUntilReady_StopsOnContextCancel proves an unsatisfiable check exits on
// context cancellation rather than looping forever.
func TestLogUntilReady_StopsOnContextCancel(t *testing.T) {
	c := &Checker{Mapper: mapperWith(), Review: fakeReviewer{allowed: false}, Logger: slog.Default()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.LogUntilReady(ctx, []Target{target()}, time.Millisecond)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("LogUntilReady did not stop on context cancel")
	}
}

func libraryTarget() Target {
	return Target{
		GVK:      schema.GroupVersionKind{Group: "jaas.metio.wtf", Version: "v1", Kind: "JsonnetLibrary"},
		Group:    "jaas.metio.wtf",
		Resource: "jsonnetlibraries",
	}
}

// nsReviewer records every review and permits it only in an allowed namespace,
// where the empty string stands for a cluster-wide review. A non-nil err is
// returned instead of a verdict.
type nsReviewer struct {
	allow map[string]bool
	err   error

	mu      sync.Mutex
	reviews []authorizationv1.ResourceAttributes
}

func (r *nsReviewer) Create(_ context.Context, sar *authorizationv1.SelfSubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SelfSubjectAccessReview, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reviews = append(r.reviews, *sar.Spec.ResourceAttributes)
	if r.err != nil {
		return nil, r.err
	}
	sar.Status.Allowed = r.allow[sar.Spec.ResourceAttributes.Namespace]
	return sar, nil
}

// assertReviews checks that exactly want reviews were sent, all in namespace ns.
func (r *nsReviewer) assertReviews(t *testing.T, want int, ns string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reviews) != want {
		t.Errorf("got %d reviews, want %d: %v", len(r.reviews), want, r.reviews)
	}
	for _, review := range r.reviews {
		if review.Namespace != ns {
			t.Errorf("%s %s reviewed in namespace %q, want %q", review.Verb, review.Resource, review.Namespace, ns)
		}
	}
}

// assertOneProblem checks that problems holds exactly one entry with the given
// namespace and reason.
func assertOneProblem(t *testing.T, problems []Problem, ns, reason string) {
	t.Helper()
	if len(problems) != 1 {
		t.Fatalf("want 1 problem, got %d: %v", len(problems), problems)
	}
	if problems[0].Namespace != ns {
		t.Errorf("namespace = %q, want %q", problems[0].Namespace, ns)
	}
	if problems[0].Reason != reason {
		t.Errorf("reason = %q, want %q", problems[0].Reason, reason)
	}
}

// TestCheck_ScopedNamespacePermitted proves that access granted only inside the
// watched namespace satisfies the check.
func TestCheck_ScopedNamespacePermitted(t *testing.T) {
	library := libraryTarget()
	reviewer := &nsReviewer{allow: map[string]bool{"tenant-a": true}}
	c := &Checker{
		Mapper:     mapperWith(snippetGVK, library.GVK),
		Review:     reviewer,
		Logger:     slog.Default(),
		Namespaces: []string{"tenant-a"},
	}
	if problems := c.Check(context.Background(), []Target{target(), library}); len(problems) != 0 {
		t.Errorf("want no problems, got %v", problems)
	}
	reviewer.assertReviews(t, 4, "tenant-a")
}

// TestCheck_ScopedNamespaceMixed proves that only the namespace lacking access
// is reported, with the RoleBinding that would fix it.
func TestCheck_ScopedNamespaceMixed(t *testing.T) {
	c := &Checker{
		Mapper:     mapperWith(snippetGVK),
		Review:     &nsReviewer{allow: map[string]bool{"tenant-a": true}},
		Logger:     slog.Default(),
		Namespaces: []string{"tenant-a", "tenant-b"},
	}
	assertOneProblem(t, c.Check(context.Background(), []Target{target()}), "tenant-b",
		"operator ServiceAccount may not list it in namespace tenant-b — grant list+watch through a RoleBinding in tenant-b")
}

// TestCheck_ClusterWideUnchanged proves that an unscoped checker reviews access
// cluster-wide.
func TestCheck_ClusterWideUnchanged(t *testing.T) {
	reviewer := &nsReviewer{allow: map[string]bool{"": true}}
	c := &Checker{Mapper: mapperWith(snippetGVK), Review: reviewer, Logger: slog.Default()}
	if problems := c.Check(context.Background(), []Target{target()}); len(problems) != 0 {
		t.Errorf("want no problems, got %v", problems)
	}
	reviewer.assertReviews(t, 2, "")
}

// TestCheck_ScopedReviewError proves that a failing access review names the
// namespace it was sent for.
func TestCheck_ScopedReviewError(t *testing.T) {
	c := &Checker{
		Mapper:     mapperWith(snippetGVK),
		Review:     fakeReviewer{err: errors.New("boom")},
		Logger:     slog.Default(),
		Namespaces: []string{"tenant-a"},
	}
	assertOneProblem(t, c.Check(context.Background(), []Target{target()}), "tenant-a",
		"cannot check RBAC (list) in namespace tenant-a: boom")
}

// TestCheck_ScopedAuthorizationAPIAbsent proves that a cluster without the
// authorization API is not asked again for the remaining namespaces.
func TestCheck_ScopedAuthorizationAPIAbsent(t *testing.T) {
	reviewer := &nsReviewer{err: apierrors.NewNotFound(
		schema.GroupResource{Group: "authorization.k8s.io", Resource: "selfsubjectaccessreviews"}, "")}
	c := &Checker{
		Mapper:     mapperWith(snippetGVK),
		Review:     reviewer,
		Logger:     slog.Default(),
		Namespaces: []string{"tenant-a", "tenant-b"},
	}
	if problems := c.Check(context.Background(), []Target{target()}); len(problems) != 0 {
		t.Errorf("want no problems, got %v", problems)
	}
	reviewer.assertReviews(t, 1, "tenant-a")
}

// TestCheck_ScopedDuplicateNamespaces proves that a namespace listed twice is
// reported once and an empty entry does not widen the review to the cluster.
func TestCheck_ScopedDuplicateNamespaces(t *testing.T) {
	reviewer := &nsReviewer{}
	c := &Checker{
		Mapper:     mapperWith(snippetGVK),
		Review:     reviewer,
		Logger:     slog.Default(),
		Namespaces: []string{"tenant-a", "tenant-a", ""},
	}
	assertOneProblem(t, c.Check(context.Background(), []Target{target()}), "tenant-a",
		"operator ServiceAccount may not list it in namespace tenant-a — grant list+watch through a RoleBinding in tenant-a")
	reviewer.assertReviews(t, 1, "tenant-a")
}

// TestCheck_ScopedMissingCRD proves that a missing CRD, which is cluster-scoped,
// is reported once however many namespaces are watched.
func TestCheck_ScopedMissingCRD(t *testing.T) {
	reviewer := &nsReviewer{}
	c := &Checker{
		Mapper:     mapperWith(),
		Review:     reviewer,
		Logger:     slog.Default(),
		Namespaces: []string{"tenant-a", "tenant-b"},
	}
	assertOneProblem(t, c.Check(context.Background(), []Target{target()}), "", "CRD is not installed")
	reviewer.assertReviews(t, 0, "")
}

// cancellingReviewer denies every review and cancels the caller's context, so
// LogUntilReady returns after a single pass.
type cancellingReviewer struct {
	cancel context.CancelFunc
}

func (r cancellingReviewer) Create(_ context.Context, sar *authorizationv1.SelfSubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SelfSubjectAccessReview, error) {
	r.cancel()
	return sar, nil
}

// TestLogUntilReady_WarnNamesNamespace proves that the warning carries the
// namespace of a scoped review and no namespace key for a cluster-wide one.
func TestLogUntilReady_WarnNamesNamespace(t *testing.T) {
	tests := []struct {
		name       string
		namespaces []string
		wantKey    bool
	}{
		{name: "scoped", namespaces: []string{"tenant-b"}, wantKey: true},
		{name: "cluster-wide"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var logs bytes.Buffer
			c := &Checker{
				Mapper:     mapperWith(snippetGVK),
				Review:     cancellingReviewer{cancel: cancel},
				Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
				Namespaces: tt.namespaces,
			}
			c.LogUntilReady(ctx, []Target{target()}, time.Hour)

			out := logs.String()
			if !strings.Contains(out, "level=WARN") {
				t.Fatalf("want a warning, got %q", out)
			}
			key := "namespace="
			if tt.wantKey {
				key = "namespace=tenant-b"
			}
			if got := strings.Contains(out, key); got != tt.wantKey {
				t.Errorf("log contains %q = %v, want %v: %q", key, got, tt.wantKey, out)
			}
		})
	}
}
