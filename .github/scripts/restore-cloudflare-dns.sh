#!/usr/bin/env bash
set -Eeuo pipefail
set +x
state=${1:?DNS rollback state required}
: "${CLOUDFLARE_API_TOKEN:?}"; : "${CLOUDFLARE_ZONE_ID:?}"
api=https://api.cloudflare.com/client/v4; umask 077
cfg=$(mktemp "${RUNNER_TEMP:-/tmp}/cloudflare-restore.XXXXXX"); trap 'rm -f "$cfg"' EXIT
printf 'header = "Authorization: Bearer %s"\nheader = "Content-Type: application/json"\n' "$CLOUDFLARE_API_TOKEN" >"$cfg"
jq -c '.[]' "$state" | while read -r entry; do
  name=$(jq -r '.name' <<<"$entry"); encoded=$(jq -rn --arg v "$name" '$v|@uri')
  current=$(curl --config "$cfg" --fail-with-body -sS "$api/zones/$CLOUDFLARE_ZONE_ID/dns_records?name=$encoded")
  current_count=$(jq '.result|length' <<<"$current"); prior_count=$(jq '.records|length' <<<"$entry")
  (( current_count <= 1 && prior_count <= 1 )) || { printf 'restore-cloudflare-dns: ambiguous record set for %s\n' "$name" >&2; exit 1; }
  if (( prior_count == 0 )); then
    if (( current_count == 1 )); then id=$(jq -r '.result[0].id' <<<"$current"); curl --config "$cfg" --fail-with-body -sS -X DELETE "$api/zones/$CLOUDFLARE_ZONE_ID/dns_records/$id" >/dev/null; fi
    continue
  fi
  record=$(jq -c '.records[0]' <<<"$entry")
  # Restore every API-supported mutable field captured before deployment while
  # excluding server-owned identifiers/timestamps. Optional metadata is kept.
  payload=$(jq '{type,name,content,ttl,proxied} + (if has("comment") then {comment} else {} end) + (if has("tags") then {tags} else {} end) + (if has("settings") then {settings} else {} end)' <<<"$record")
  if (( current_count == 1 )); then
    id=$(jq -r '.result[0].id' <<<"$current")
    curl --config "$cfg" --fail-with-body -sS -X PATCH --data "$payload" "$api/zones/$CLOUDFLARE_ZONE_ID/dns_records/$id" >/dev/null
  else
    curl --config "$cfg" --fail-with-body -sS -X POST --data "$payload" "$api/zones/$CLOUDFLARE_ZONE_ID/dns_records" >/dev/null
  fi
done
