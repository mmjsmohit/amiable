#!/usr/bin/env bash
set -Eeuo pipefail

# controller-runtime GetConfig() checks KUBECONFIG env var first. Decode the
# same base64 kubeconfig the GitHub Actions deploy workflow uses so the primary
# backend can talk to the LKE cluster from Railway.
if [[ -n "${LKE_KUBECONFIG_B64:-}" ]]; then
  KUBECONFIG="$(mktemp)"
  export KUBECONFIG
  # Restrictive permissions — the file holds a cluster credential.
  printf '%s\n' "$LKE_KUBECONFIG_B64" | base64 -d >"$KUBECONFIG"
  chmod 600 "$KUBECONFIG"
  # Don't leak the decoded value into child process environments.
  unset LKE_KUBECONFIG_B64
fi

exec /primary-backend
