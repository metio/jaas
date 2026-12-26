---
title: Pending
description: The operator has observed the snippet, but its first reconcile has not written a verdict yet
tags: [runbooks, troubleshooting, lifecycle]
---

## Symptom

`kubectl get jsonnetsnippet --output wide` shows `READY=Unknown` and `REASON=Pending` on a newly created snippet.

## Cause

The operator has observed the snippet, and its first reconcile has not written a verdict yet. Transient by design: the first verdict replaces `Pending` with `Synced` or a failure reason, and a snippet that has a verdict never returns to `Pending`.

## Diagnosis

Read when the snippet became `Pending`:

```shell
kubectl --namespace <ns> get jsonnetsnippet <name> \
  --output jsonpath='{.status.conditions[?(@.type=="Ready")].lastTransitionTime}'
```

If that is more than ~30 seconds ago, check in this order:

1. **The operator runs.** `kubectl --namespace <jaas-ns> get pods` lists a running pod, `jaas_operator_available` is `1`, and `GET /operator` on the management port answers `200`. Otherwise, follow [operator-unavailable](/runbooks/operator-unavailable/).
2. **A live replica holds the lease.** `kubectl --namespace <jaas-ns> get lease` shows the holder. Only that replica reconciles.
3. **The evaluation is not held back by the concurrency cap.** `kubectl --namespace <ns> describe jsonnetsnippet <name>` shows `EvalUnavailable` Warning events, and `jaas_snippet_eval_unavailable_total` climbs, while the cap is full.
4. **The snippet is not rate-limited.** The same command shows `RateLimited` Warning events when the per-snippet re-render budget is spent.
5. **The reconcile does not error before its verdict.** `kubectl --namespace <jaas-ns> logs deploy/jaas` repeats an error that names the snippet. One cause is a tenant ServiceAccount without `patch` on `externalartifacts/status`: the log repeats the forbidden status patch, and the `ExternalArtifact` has no `status.artifact`.

Neither `EvalUnavailable` nor `RateLimited` touches the Ready condition, so the snippet stays `Pending` until an evaluation goes through.

## Remediation

If transient, wait. If persistent:

- On an error in the operator's logs, fix what it names. For a forbidden `externalartifacts/status` patch, grant the verb with the Role in [rbacdenied](/runbooks/rbacdenied/).
- Restart the operator: `kubectl --namespace <jaas-ns> rollout restart deploy/jaas`.
- On `EvalUnavailable`, raise `--max-concurrent-evals` or find the snippet that occupies the slots; see [eval-saturation](/runbooks/eval-saturation/).
- On `RateLimited`, raise `--rerender-rate` or `--rerender-burst`.

Adding replicas does not help: only the lease holder reconciles, one snippet at a time.
