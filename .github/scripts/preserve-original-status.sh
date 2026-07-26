#!/usr/bin/env bash
set -Eeuo pipefail
original=${1:?original status required}; shift
[[ "$original" =~ ^[1-9][0-9]*$ ]] || { printf 'invalid original status\n' >&2; exit 2; }
set +e
"$@"; rollback_status=$?
set -e
if (( rollback_status == 0 )); then printf 'Rollback succeeded after deployment failure %s.\n' "$original" >&2
else printf 'Rollback failed with %s after deployment failure %s.\n' "$rollback_status" "$original" >&2
fi
exit "$original"
