#!/usr/bin/env bash
# SPDX-FileCopyrightText: The stageset-controller Authors
# SPDX-License-Identifier: 0BSD
#
# Install the Istio control plane for the service-mesh enforcement smoke. The
# chart's serviceMesh engine=istio renders security.istio.io AuthorizationPolicy
# (+ optional PeerAuthentication); this installs istiod from the Helm charts
# shipped in Istio's GitHub release archive (base provides the CRDs,
# istio-control/istio-discovery the control plane). The archive is checked
# against the release's published SHA-256 before anything is extracted. The
# hosted chart repository and its OCI mirror refuse anonymous pulls, and the
# release archive carries the same charts. Sidecar injection is left to
# per-namespace `istio-injection=enabled` labels the workflow/scenario sets
# BEFORE the workloads start. Usage:
#   setup-istio.sh [istio-version]
set -euo pipefail
VERSION="${1:-1.24.2}"
ARCHIVE="istio-${VERSION}-linux-amd64.tar.gz"
URL="https://github.com/istio/istio/releases/download/${VERSION}/${ARCHIVE}"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
curl -sSfL --retry 3 -o "${WORK}/${ARCHIVE}" "${URL}"
WANT="$(curl -sSfL --retry 3 "${URL}.sha256" | awk '{print $1}')"
GOT="$(sha256sum "${WORK}/${ARCHIVE}" | awk '{print $1}')"
if [[ -z "${WANT}" || "${WANT}" != "${GOT}" ]]; then
  echo "setup-istio: ${ARCHIVE} sha256 ${GOT} does not match the published ${WANT:-<empty>}" >&2
  exit 1
fi
tar -xzf "${WORK}/${ARCHIVE}" -C "${WORK}" "istio-${VERSION}/manifests/charts"
CHARTS="${WORK}/istio-${VERSION}/manifests/charts"

kubectl create namespace istio-system --dry-run=client -o yaml | kubectl apply -f -
helm upgrade --install istio-base "${CHARTS}/base" \
  --namespace istio-system --set defaultRevision=default --wait
helm upgrade --install istiod "${CHARTS}/istio-control/istio-discovery" \
  --namespace istio-system --wait
kubectl -n istio-system rollout status deployment/istiod --timeout=300s
