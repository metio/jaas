/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

// Package startupcheck reports, at boot, which of the operator's watched
// resources are not yet reconcilable — a CRD that is not installed, or one the
// operator ServiceAccount may not list/watch. It only logs: the manager's large
// cache-sync timeout is what keeps the process alive and retrying, so a missing
// CRD or incomplete RBAC (a ClusterRole, or the RoleBinding of a watched
// namespace) degrades to "not ready, waiting" instead of a crash-loop, and
// self-heals the moment the prerequisite appears. This turns the raw client-go
// reflector "forbidden" spam into one clear, actionable line.
package startupcheck

import (
	"context"
	"log/slog"
	"slices"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Target is a resource the manager watches. Group/Resource address the
// SelfSubjectAccessReview; GVK resolves the CRD through the RESTMapper.
type Target struct {
	GVK      schema.GroupVersionKind
	Group    string
	Resource string
}

// Problem is an unmet watch prerequisite.
type Problem struct {
	Target Target
	// Namespace is where access was reviewed; empty for a cluster-wide review or
	// a missing CRD.
	Namespace string
	Reason    string
}

// AccessReviewer creates SelfSubjectAccessReviews — satisfied by
// client-go's authorizationv1 SelfSubjectAccessReviewInterface.
type AccessReviewer interface {
	Create(ctx context.Context, sar *authorizationv1.SelfSubjectAccessReview, opts metav1.CreateOptions) (*authorizationv1.SelfSubjectAccessReview, error)
}

// Checker verifies watch prerequisites against the live cluster.
type Checker struct {
	Mapper apimeta.RESTMapper
	Review AccessReviewer
	Logger *slog.Logger
	// Namespaces are the namespaces the operator's informers are scoped to; empty
	// means cluster-wide. Access is reviewed in each, since a RoleBinding there
	// grants what a scoped informer needs.
	Namespaces []string
}

// verbs the operator needs on each watched resource to run its informer.
var requiredVerbs = []string{"list", "watch"}

// Check returns the unmet prerequisites among targets: a CRD the RESTMapper
// cannot resolve (not installed) or a resource the operator SA may not
// list/watch (RBAC), reported once per namespace that lacks access. An
// access-review API error is reported rather than assumed allowed, so a
// transient failure surfaces instead of hiding a real gap.
func (c *Checker) Check(ctx context.Context, targets []Target) []Problem {
	// A DeferredDiscoveryRESTMapper caches misses, so a CRD installed after boot
	// stays invisible until the cache is dropped.
	if resetter, ok := c.Mapper.(interface{ Reset() }); ok {
		resetter.Reset()
	}
	var problems []Problem
	for _, t := range targets {
		if _, err := c.Mapper.RESTMapping(t.GVK.GroupKind(), t.GVK.Version); err != nil {
			problems = append(problems, Problem{Target: t, Reason: "CRD is not installed"})
			continue
		}
		for _, ns := range c.reviewScopes() {
			reason, skip := c.reviewAccess(ctx, t, ns)
			if skip {
				break
			}
			if reason != "" {
				problems = append(problems, Problem{Target: t, Namespace: ns, Reason: reason})
			}
		}
	}
	return problems
}

// reviewScopes lists the distinct namespaces to review access in. The empty
// string addresses the whole cluster and is the only scope when no namespace is
// configured.
func (c *Checker) reviewScopes() []string {
	var scopes []string
	for _, ns := range c.Namespaces {
		if ns != "" && !slices.Contains(scopes, ns) {
			scopes = append(scopes, ns)
		}
	}
	if len(scopes) == 0 {
		return []string{""}
	}
	return scopes
}

// reviewAccess returns why the operator ServiceAccount cannot run an informer on
// t in ns, or an empty reason when it can. skip reports that the authorization
// API is unavailable, so access cannot be judged in any namespace.
func (c *Checker) reviewAccess(ctx context.Context, t Target, ns string) (reason string, skip bool) {
	for _, verb := range requiredVerbs {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: ns,
					Group:     t.Group,
					Resource:  t.Resource,
					Verb:      verb,
				},
			},
		}
		resp, err := c.Review.Create(ctx, review, metav1.CreateOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return "", true
		case err != nil && ns != "":
			return "cannot check RBAC (" + verb + ") in namespace " + ns + ": " + err.Error(), false
		case err != nil:
			return "cannot check RBAC (" + verb + "): " + err.Error(), false
		case !resp.Status.Allowed:
			return denialReason(verb, ns), false
		}
	}
	return "", false
}

// denialReason names the missing verb and the narrowest grant that supplies it:
// a RoleBinding for a watched namespace, the ClusterRole for a cluster-wide
// operator.
func denialReason(verb, ns string) string {
	if ns == "" {
		return "operator ServiceAccount may not " + verb + " it — grant list+watch in the operator ClusterRole"
	}
	return "operator ServiceAccount may not " + verb + " it in namespace " + ns + " — grant list+watch through a RoleBinding in " + ns
}

// LogUntilReady polls Check every interval, logging one clear WARN per unmet
// prerequisite, until all are met (or ctx is cancelled). It returns without
// error either way — it is diagnostic, never a gate. The first all-clear pass
// logs an INFO so the recovery is visible in the log.
func (c *Checker) LogUntilReady(ctx context.Context, targets []Target, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	warned := false
	for {
		problems := c.Check(ctx, targets)
		if len(problems) == 0 {
			if warned {
				c.Logger.Info("all watched resources are now installed and permitted; reconciliation can proceed")
			}
			return
		}
		warned = true
		for _, p := range problems {
			attrs := []any{
				"resource", p.Target.Resource + "." + p.Target.Group,
				"reason", p.Reason,
			}
			if p.Namespace != "" {
				attrs = append(attrs, "namespace", p.Namespace)
			}
			c.Logger.Warn("waiting for a watched resource before reconciling", attrs...)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
