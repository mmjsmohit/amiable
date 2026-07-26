#!/usr/bin/env bash
set -Eeuo pipefail
set +x

die() { printf 'upsert-cloudflare-dns: %s\n' "$*" >&2; exit 1; }
: "${CLOUDFLARE_API_TOKEN:?CLOUDFLARE_API_TOKEN is required}"
: "${CLOUDFLARE_ZONE_ID:?CLOUDFLARE_ZONE_ID is required}"
: "${CLOUDFLARE_ZONE_NAME:?CLOUDFLARE_ZONE_NAME is required}"
: "${ROUTER_DOMAIN:?ROUTER_DOMAIN is required}"
ttl=${DNS_TTL:-300}
address_type=${1:?usage: upsert-cloudflare-dns.sh <A|CNAME> <address>}
address=${2:?address is required}
[[ "$address_type" == A || "$address_type" == CNAME ]] || die "record type must be A or CNAME"
[[ "$ttl" =~ ^[0-9]+$ ]] || die "DNS_TTL must be numeric"
[[ "$ROUTER_DOMAIN" == "$CLOUDFLARE_ZONE_NAME" || "$ROUTER_DOMAIN" == *.$CLOUDFLARE_ZONE_NAME ]] || die "router domain is outside the configured zone"
if [[ "$address_type" == A ]]; then python3 -c 'import ipaddress,sys; ipaddress.IPv4Address(sys.argv[1])' "$address" 2>/dev/null || die "invalid IPv4 address"
else [[ "$address" =~ ^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]{2,63}\.?$ ]] || die "invalid CNAME target"
fi

api=https://api.cloudflare.com/client/v4
umask 077
curl_config=$(mktemp "${RUNNER_TEMP:-/tmp}/cloudflare-curl.XXXXXX")
trap 'rm -f "$curl_config"' EXIT
printf 'header = "Authorization: Bearer %s"\nheader = "Content-Type: application/json"\n' "$CLOUDFLARE_API_TOKEN" >"$curl_config"
zone=$(curl --config "$curl_config" --fail-with-body -sS "$api/zones/$CLOUDFLARE_ZONE_ID")
[[ $(jq -r '.success' <<<"$zone") == true ]] || die "Cloudflare zone lookup failed"
[[ $(jq -r '.result.name' <<<"$zone") == "$CLOUDFLARE_ZONE_NAME" ]] || die "zone ID/name mismatch"

state_file=${DNS_ROLLBACK_FILE:-}
[[ -z "$state_file" ]] || printf '[]\n' >"$state_file"

for name in "$ROUTER_DOMAIN" "*.5000.$ROUTER_DOMAIN" "*.3000.$ROUTER_DOMAIN"; do
  encoded=$(jq -rn --arg v "$name" '$v|@uri')
  existing=$(curl --config "$curl_config" --fail-with-body -sS "$api/zones/$CLOUDFLARE_ZONE_ID/dns_records?name=$encoded")
  if [[ -n "$state_file" ]]; then
    jq --arg name "$name" --argjson records "$(jq '.result' <<<"$existing")" '. += [{name:$name,records:$records}]' "$state_file" >"$state_file.tmp" && mv "$state_file.tmp" "$state_file"
  fi
  count=$(jq '.result | length' <<<"$existing")
  (( count <= 1 )) || die "multiple records already exist for $name"
  if (( count == 1 )); then
    old_type=$(jq -r '.result[0].type' <<<"$existing")
    [[ "$old_type" == "$address_type" ]] || die "conflicting $old_type record exists for $name"
    id=$(jq -r '.result[0].id' <<<"$existing")
    method=PATCH; url="$api/zones/$CLOUDFLARE_ZONE_ID/dns_records/$id"
  else
    method=POST; url="$api/zones/$CLOUDFLARE_ZONE_ID/dns_records"
  fi
  # PATCH existing records with routing fields only. Cloudflare-managed and
  # operator metadata (comment, tags, settings) remains untouched.
  payload=$(jq -cn --arg type "$address_type" --arg name "$name" --arg content "$address" --argjson ttl "$ttl" '{type:$type,name:$name,content:$content,ttl:$ttl,proxied:false}')
  result=$(curl --config "$curl_config" --fail-with-body -sS -X "$method" --data "$payload" "$url")
  [[ $(jq -r '.success' <<<"$result") == true ]] || die "DNS upsert failed for $name"
  [[ $(jq -r '.result.proxied' <<<"$result") == false ]] || die "record unexpectedly became proxied"
  printf 'DNS-only %s record reconciled for %s\n' "$address_type" "$name"
done
