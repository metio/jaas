---
title: Upgrading
description: Actions required when upgrading JaaS between releases — a release with no section here needs no migration.
tags: [installation, upgrade, migration, helm]
---

This page lists the actions required when upgrading JaaS. A release with no
section here needs no migration — a plain `helm upgrade` (or new image tag)
suffices.

## Next release

A Flux `Kustomization` that names a JaaS `ExternalArtifact` now applies the
rendered manifests. Before this release it applied nothing and still reported
`Ready`. **Review what such Kustomizations target before upgrading**: their
objects are created or changed on the first reconcile after the upgrade.

The tarball of a snippet with `spec.output: rendered`, the default, gains a
`kustomization.yaml` that lists `rendered.json`. `rendered.json` keeps its name
and content.

The revision of a rendered artifact now covers both files, so every such snippet
publishes once under a new revision after the upgrade, and consumers reconcile
once. Snippets with `spec.output: source` keep their revision,
except one whose `sourceRef` is a rendered artifact: it republishes the added
`kustomization.yaml` too, so its revision also changes once.

A Kustomization fails its build when the output is a bare top-level array of
objects or is not a Kubernetes manifest, such as a Grafana dashboard model.
Render one object or a v1 `List` instead, or remove the Kustomization.

## 2026.12.28

A newly created `JsonnetSnippet` shows `Ready=Unknown` with reason `Pending`
until its first reconcile writes a verdict. Before this release it showed no
`Ready` condition in that window. Tooling that took the absence of the condition
as "not reconciled yet" has to accept `Unknown` as well; `kubectl wait
--for=condition=Ready` behaves as before.

Health checks based on kstatus, such as those of Flux, read a new snippet as
`InProgress` until that verdict. Without a `Ready` condition they read it as
`Current`, so they could report it healthy before anything was rendered.

## 2026.9.25092339

An operator that cannot reach the apiserver no longer ends the process. The pod
stays `Running` and retries its manager in place, so the failures that used to
show up as `CrashLoopBackOff` — egress denied to the apiserver, an incomplete
ClusterRole, CRDs not installed — now show up as a pod that is `Running`, not
`Ready`, and reconciling nothing. `/jsonnet` keeps serving throughout.

Alerting that watched container restarts for this class of failure goes quiet.
Watch the operator's own signals instead:

```promql
# The operator is not reconciling at all.
jaas_operator_available == 0
```

`GET /operator` on the management port carries the same state with the reason
attached, and [operator-unavailable](/runbooks/operator-unavailable/) covers
diagnosis. Readiness behaves as before: a pod whose manager has never synced
stays out of its Services, which still halts a rolling update.
