---
title: ServiceAccountNotFound
description: The ServiceAccount the snippet acts as does not exist in the snippet's namespace
tags: [runbooks, troubleshooting, rbac]
---

## Symptom

`READY=False`, `REASON=ServiceAccountNotFound`. The message names the ServiceAccount and the namespace it was looked up in.

## Cause

The snippet's effective ServiceAccount, `spec.serviceAccountName` or the operator's `--default-service-account`, is absent from the snippet's namespace. Either it was never created, or it was deleted after a good render. The operator mints every tenant token from that ServiceAccount, so without it the snippet can neither fetch its sources nor publish its ExternalArtifact.

A ServiceAccount that is set but absent is this reason; one that is not configured at all is [ServiceAccountMissing](/runbooks/serviceaccountmissing/).

## Diagnosis

```shell
kubectl --namespace <ns> get jsonnetsnippet <name> --output jsonpath='{.spec.serviceAccountName}'
kubectl --namespace <ns> get serviceaccount <sa>
```

An empty `spec.serviceAccountName` means the operator's `--default-service-account` applies.

## Remediation

Pick one:

1. Create the ServiceAccount in the snippet's namespace, together with the RoleBinding that grants it what the snippet reads and writes.
2. Point `spec.serviceAccountName` at a ServiceAccount that exists.

The operator does not watch ServiceAccounts. It retries a snippet in this state about once a minute, so the snippet recovers within a minute of the fix without any further change. While the ServiceAccount stays absent, `jaas_tenant_token_mint_failures_total{namespace, serviceAccount}` rises once a minute.
