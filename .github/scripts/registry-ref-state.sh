#!/usr/bin/env bash
set -Eeuo pipefail

die() { printf 'registry-ref-state: %s\n' "$*" >&2; exit 1; }
ref=${1:?usage: registry-ref-state.sh <registry-reference>}
err=$(mktemp "${RUNNER_TEMP:-/tmp}/registry-state.XXXXXX")
trap 'rm -f "$err"' EXIT
if digest=$(crane digest "$ref" 2>"$err"); then
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || die "registry returned an invalid digest for $ref"
  printf 'present %s\n' "$digest"
elif grep -Eqi 'MANIFEST_UNKNOWN|manifest unknown|404 Not Found|NAME_UNKNOWN' "$err"; then
  printf 'absent\n'
else
  cat "$err" >&2
  die "registry lookup failed without a confirmed not-found response for $ref"
fi
