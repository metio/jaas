#!/usr/bin/env bash
# SPDX-FileCopyrightText: The jaas Authors
# SPDX-License-Identifier: 0BSD
#
# Install the Istio control plane for the service-mesh enforcement smoke. The
# chart's serviceMesh engine=istio renders security.istio.io AuthorizationPolicy
# (+ optional PeerAuthentication); this installs istiod from the official Helm
# charts (base provides the CRDs, istiod the control plane). The charts come
# from the GitHub release archive (manifests/charts/), because Istio's
# Google-hosted chart sources (the istio-release.storage.googleapis.com helm
# repository and oci://gcr.io/istio-release/charts) refuse anonymous pulls.
# Sidecar injection is left to per-namespace `istio-injection=enabled` labels
# the workflow/scenario sets BEFORE the workloads start. Usage:
#   setup-istio.sh [istio-version]
set -euo pipefail
VERSION="${1:-1.24.2}"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
curl -fsSL --retry 3 \
  "https://github.com/istio/istio/releases/download/${VERSION}/istio-${VERSION}-linux-amd64.tar.gz" |
  tar -xz -C "${WORK}" "istio-${VERSION}/manifests/charts"
CHARTS="${WORK}/istio-${VERSION}/manifests/charts"

kubectl create namespace istio-system --dry-run=client -o yaml | kubectl apply -f -
helm upgrade --install istio-base "${CHARTS}/base" \
  --namespace istio-system --set defaultRevision=default --wait
helm upgrade --install istiod "${CHARTS}/istio-control/istio-discovery" \
  --namespace istio-system --wait
kubectl -n istio-system rollout status deployment/istiod --timeout=300s
