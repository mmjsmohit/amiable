#!/usr/bin/env bash
set -Eeuo pipefail
root=$(git rev-parse --show-toplevel); cd "$root"; tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT

# Registry lookup is genuinely tri-state: only confirmed 404 is absence.
cat >"$tmp/crane" <<'EOF'
#!/usr/bin/env bash
case ${REGISTRY_SCENARIO:?} in present) echo sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa;; absent) echo 'MANIFEST_UNKNOWN: 404 Not Found' >&2; exit 1;; error) echo '500 registry unavailable' >&2; exit 1;; esac
EOF
chmod +x "$tmp/crane"
[[ $(PATH="$tmp:$PATH" REGISTRY_SCENARIO=present .github/scripts/registry-ref-state.sh ghcr.io/x/y:t) == present* ]]
[[ $(PATH="$tmp:$PATH" REGISTRY_SCENARIO=absent .github/scripts/registry-ref-state.sh ghcr.io/x/y:t) == absent ]]
if PATH="$tmp:$PATH" REGISTRY_SCENARIO=error .github/scripts/registry-ref-state.sh ghcr.io/x/y:t >/dev/null 2>&1; then exit 1; fi

# Release destination reassignment fails closed.
cat >"$tmp/crane" <<'EOF'
#!/usr/bin/env bash
if [[ "$2" == *':sha-'* ]]; then echo sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
elif [[ "$2" == *':v1.0.0' ]]; then echo sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
else exit 2; fi
EOF
cat >"$tmp/ok" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$tmp/crane" "$tmp/ok"
if PATH="$tmp:$PATH" PUBLISH_VERIFY_COMMAND="$tmp/ok" PUBLISH_RESOLVE_COMMAND="$tmp/ok" GHCR_OWNER=mmjsmohit .github/scripts/publish-immutable.sh release llm-proxy aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa v1.0.0 >/dev/null 2>&1; then exit 1; fi

# Buildx OCI archives are extracted before Trivy receives the layout directory.
mkdir "$tmp/publish"
cat >"$tmp/publish/crane" <<'EOF'
#!/usr/bin/env bash
if [[ -e "${MOCK_PUBLISH:?}/pushed" ]]; then
  echo sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
else
  echo 'MANIFEST_UNKNOWN: 404 Not Found' >&2
  exit 1
fi
EOF
cat >"$tmp/publish/docker" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
metadata= archive=
while (($#)); do
  case $1 in
    --metadata-file) metadata=$2; shift 2 ;;
    --output) archive=${2#type=oci,dest=}; shift 2 ;;
    *) shift ;;
  esac
done
printf '{"containerimage.digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}\n' >"$metadata"
layout=$(mktemp -d)
printf '{"imageLayoutVersion":"1.0.0"}\n' >"$layout/oci-layout"
printf '{"schemaVersion":2,"manifests":[]}\n' >"$layout/index.json"
tar -cf "$archive" -C "$layout" .
rm -rf "$layout"
EOF
cat >"$tmp/publish/trivy" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
while (($#)); do [[ $1 == --input ]] && { input=$2; break; }; shift; done
[[ -d ${input:?} && -f "$input/oci-layout" && -f "$input/index.json" ]]
EOF
cat >"$tmp/publish/skopeo" <<'EOF'
#!/usr/bin/env bash
[[ $1 == copy && $2 == --all && $3 == --preserve-digests ]]
touch "${MOCK_PUBLISH:?}/pushed"
EOF
chmod +x "$tmp/publish/"{crane,docker,trivy,skopeo}
publish_out="$tmp/publish/out"
PATH="$tmp/publish:$PATH" MOCK_PUBLISH="$tmp/publish" GITHUB_OUTPUT="$publish_out" GHCR_OWNER=mmjsmohit \
  .github/scripts/publish-immutable.sh sha llm-proxy aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
grep -q '^pushed=true$' "$publish_out"
grep -q '^digest=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa$' "$publish_out"

# Rotation mock: an expected-image provisioning Sandbox is never deleted; a
# claim race is skipped; the exact newly created pool-owned Sandbox must become Ready.
mkdir "$tmp/rotation"; : >"$tmp/rotation/log"; echo 0 >"$tmp/rotation/stale_reads"
cat >"$tmp/rotation/kubectl" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
d=${MOCK_ROTATION:?}; echo "$*" >>"$d/log"
owner='[{"uid":"pool-uid","kind":"SandboxWarmPool","name":"react-agent-warm-pool"}]'
sandbox(){ printf '{"metadata":{"name":"%s","ownerReferences":%s},"status":{"podName":"pod-%s"}}\n' "$1" "$2" "$1"; }
if [[ "$1 $2" == 'get sandboxwarmpool' ]]; then echo '{"metadata":{"uid":"pool-uid"}}'; exit; fi
if [[ "$1 $2" == 'get sandboxes' ]]; then
  if grep -q 'delete sandbox stale-a' "$d/log"; then echo "{\"items\":[$(sandbox expected-new "$owner"),$(sandbox replacement-new "$owner"),$(sandbox safety-ready "$owner")]}"
  else echo "{\"items\":[$(sandbox stale-a "$owner"),$(sandbox expected-new "$owner"),$(sandbox safety-ready "$owner")]}"; fi; exit
fi
if [[ "$1 $2" == 'get sandbox' ]]; then
  n=$3
  if [[ "$n" == stale-a ]]; then c=$(cat "$d/stale_reads"); echo $((c+1)) >"$d/stale_reads"; if (( c==1 )); then sandbox "$n" '[{"uid":"claim","kind":"SandboxClaim","name":"race"}]'; else sandbox "$n" "$owner"; fi
  else sandbox "$n" "$owner"; fi; exit
fi
if [[ "$1 $2" == 'get pod' ]]; then
  n=$3; if [[ "$n" == pod-stale-a ]]; then image=ghcr.io/mmjsmohit/react-agent-runner@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd; ready=True; id=sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
  elif [[ "$n" == pod-expected-new ]]; then image=$REACT_AGENT_RUNNER_REF; ready=False; id=''
  else image=$REACT_AGENT_RUNNER_REF; ready=True; id=$REACT_AGENT_RUNNER_CHILD_DIGEST; fi
  printf '{"spec":{"containers":[{"name":"react-agent","image":"%s","env":[{"valueFrom":{"secretKeyRef":{"name":"amiable-secrets"}}}]}]},"status":{"conditions":[{"type":"Ready","status":"%s"}],"containerStatuses":[{"name":"react-agent","imageID":"registry@%s"}]}}\n' "$image" "$ready" "$id"; exit
fi
if [[ "$1 $2" == 'get pods' ]]; then echo '{"items":[]}'; exit; fi
if [[ "$1 $2" == 'delete sandbox' ]]; then exit; fi
exit 2
EOF
chmod +x "$tmp/rotation/kubectl"; out="$tmp/rotation/out"
PATH="$tmp/rotation:$PATH" MOCK_ROTATION="$tmp/rotation" GITHUB_OUTPUT="$out" EXPECTED_WARM_REPLICAS=2 ROTATION_SLEEP_SECONDS=0 ROTATION_TIMEOUT_SECONDS=20 REACT_AGENT_RUNNER_REF=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc REACT_AGENT_RUNNER_CHILD_DIGEST=sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee .github/scripts/rotate-warm-sandboxes.sh >/dev/null
grep -q '^removed=stale-a$' "$out"; grep -q '^replacements=replacement-new$' "$out"
if grep -q 'delete sandbox expected-new' "$tmp/rotation/log"; then exit 1; fi

# The final pre-delete guard counts actual Ready Pods without trusting template
# classification. It must retain the sole Ready member until another unclaimed
# pool member is Ready, then permit one-at-a-time replacement.
mkdir "$tmp/ready-floor"; : >"$tmp/ready-floor/log"; echo 0 >"$tmp/ready-floor/standby_reads"
cat >"$tmp/ready-floor/kubectl" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
d=${MOCK_READY_FLOOR:?}; echo "$*" >>"$d/log"; owner='[{"uid":"pool-uid","kind":"SandboxWarmPool","name":"react-agent-warm-pool"}]'
sandbox(){ printf '{"metadata":{"name":"%s","ownerReferences":%s},"status":{"podName":"pod-%s"}}\n' "$1" "$owner" "$1"; }
if [[ "$1 $2" == 'get sandboxwarmpool' ]]; then echo '{"metadata":{"uid":"pool-uid"}}'; exit; fi
if [[ "$1 $2" == 'get sandboxes' ]]; then if grep -q 'delete sandbox sole-ready' "$d/log"; then echo "{\"items\":[$(sandbox replacement),$(sandbox standby)]}"; else echo "{\"items\":[$(sandbox sole-ready),$(sandbox standby)]}"; fi; exit; fi
if [[ "$1 $2" == 'get sandbox' ]]; then sandbox "$3"; exit; fi
if [[ "$1 $2" == 'get pod' ]]; then
  ready=True; image=$REACT_AGENT_RUNNER_REF; id=$REACT_AGENT_RUNNER_CHILD_DIGEST
  if [[ "$3" == pod-sole-ready ]]; then image=ghcr.io/mmjsmohit/react-agent-runner@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd; id=sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
  elif [[ "$3" == pod-standby ]]; then reads=$(cat "$d/standby_reads"); echo $((reads+1)) >"$d/standby_reads"; if (( reads < 2 )); then ready=False; id=''; else echo standby-ready >>"$d/log"; fi
  fi
  printf '{"spec":{"containers":[{"name":"react-agent","image":"%s","env":[{"valueFrom":{"secretKeyRef":{"name":"amiable-secrets"}}}]}]},"status":{"conditions":[{"type":"Ready","status":"%s"}],"containerStatuses":[{"name":"react-agent","imageID":"registry@%s"}]}}\n' "$image" "$ready" "$id"; exit
fi
if [[ "$1 $2" == 'get pods' ]]; then echo '{"items":[]}'; exit; fi
if [[ "$1 $2" == 'delete sandbox' ]]; then exit; fi
exit 2
EOF
chmod +x "$tmp/ready-floor/kubectl"; ready_floor_out="$tmp/ready-floor/out"
PATH="$tmp/ready-floor:$PATH" MOCK_READY_FLOOR="$tmp/ready-floor" GITHUB_OUTPUT="$ready_floor_out" EXPECTED_WARM_REPLICAS=2 ROTATION_SLEEP_SECONDS=0 ROTATION_TIMEOUT_SECONDS=20 REACT_AGENT_RUNNER_REF=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc REACT_AGENT_RUNNER_CHILD_DIGEST=sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee .github/scripts/rotate-warm-sandboxes.sh >"$tmp/ready-floor/stdout"
grep -q 'Waiting to delete sole-ready: only 1 pool-owned unclaimed Pods are Ready; require 2.' "$tmp/ready-floor/stdout"
standby_ready_line=$(grep -n '^standby-ready$' "$tmp/ready-floor/log" | head -1 | cut -d: -f1)
delete_sole_line=$(grep -n 'delete sandbox sole-ready' "$tmp/ready-floor/log" | head -1 | cut -d: -f1)
(( standby_ready_line < delete_sole_line ))
grep -q '^removed=sole-ready$' "$ready_floor_out"

# Force mode rotates same-image pre-change warm Sandboxes and waits for each
# replacement before deleting the next one.
mkdir "$tmp/force"; : >"$tmp/force/log"
cat >"$tmp/force/template.json" <<'EOF'
{"apiVersion":"agents.x-k8s.io/v1alpha1","kind":"SandboxTemplate","metadata":{"name":"react-agent-template","namespace":"default"},"spec":{"networkPolicyManagement":"Unmanaged","podTemplate":{"metadata":{"labels":{"app.kubernetes.io/name":"amiable-react-agent"}},"spec":{"dnsPolicy":"ClusterFirst"}}}}
EOF
cat >"$tmp/force/policy.json" <<'EOF'
{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"amiable-react-agent-network-policy","namespace":"default"},"spec":{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"amiable-react-agent"}},"policyTypes":["Ingress","Egress"],"ingress":[{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"default"}},"podSelector":{"matchLabels":{"app":"sandbox-router"}}}]}],"egress":[{"to":[{"ipBlock":{"cidr":"0.0.0.0/0","except":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","169.254.0.0/16"]}}],"ports":[{"protocol":"TCP","port":80},{"protocol":"TCP","port":443}]},{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"default"}},"podSelector":{"matchLabels":{"app":"llm-proxy"}}}],"ports":[{"protocol":"TCP","port":8090}]}]}}
EOF
cat >"$tmp/force/policy-absent.json" <<'EOF'
{"absent":true,"kind":"networkpolicy","name":"amiable-react-agent-network-policy","namespace":"default"}
EOF
echo 0 >"$tmp/force/replacement_a_reads"
echo 0 >"$tmp/force/replacement_pod_reads"
echo 0 >"$tmp/force/selector_reads"
cat >"$tmp/force/kubectl" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
d=${MOCK_FORCE:?}; echo "$*" >>"$d/log"; owner='[{"uid":"pool-uid","kind":"SandboxWarmPool","name":"react-agent-warm-pool"}]'
sandbox(){ printf '{"metadata":{"name":"%s","ownerReferences":%s},"spec":{"podTemplate":{"metadata":{"labels":{"app.kubernetes.io/name":"amiable-react-agent"}},"spec":{"automountServiceAccountToken":false,"dnsPolicy":"%s"}}},"status":{"podName":"pod-%s"}}' "$1" "${2:-$owner}" "${3:-ClusterFirst}" "$1"; }
deleted_a=$(grep -c 'delete sandbox warm-a' "$d/log" || true); deleted_b=$(grep -c 'delete sandbox warm-b' "$d/log" || true)
if [[ "$1 $2" == 'get sandboxwarmpool' ]]; then echo '{"metadata":{"uid":"pool-uid"}}'; exit; fi
if [[ "$1 $2" == 'get sandboxtemplate' ]]; then cat "$d/template.json"; exit; fi
if [[ "$1 $2" == 'get networkpolicy' ]]; then [[ ${MOCK_FORCE_POLICY_ABSENT:-false} == true ]] && exit 1; cat "$d/policy.json"; exit; fi
if [[ "$1 $2" == 'get sandboxes' ]]; then
  items=(); (( deleted_a==0 )) && items+=("$(sandbox warm-a)") || items+=("$(sandbox replacement-a)"); (( deleted_b==0 )) && items+=("$(sandbox warm-b)") || items+=("$(sandbox replacement-b)"); items+=("$(sandbox react-agent-warm-pool-864gj '[{"uid":"claim-active","kind":"SandboxClaim","name":"active-claim"}]')")
  (IFS=,; echo "{\"items\":[${items[*]}]}"); exit
fi
if [[ "$1 $2" == 'get sandbox' ]]; then
  if [[ "$3" == react-agent-warm-pool-864gj ]]; then sandbox "$3" '[{"uid":"claim-active","kind":"SandboxClaim","name":"active-claim"}]'
  elif [[ "$3" == replacement-a ]]; then reads=$(cat "$d/replacement_a_reads"); echo $((reads+1)) >"$d/replacement_a_reads"; if (( reads < 1 )); then sandbox "$3" "$owner" None; else sandbox "$3"; fi
  else sandbox "$3"; fi
  echo; exit
fi
if [[ "$1 $2" == 'get pod' ]]; then
  label=amiable-react-agent
  if [[ "$3" == pod-replacement-a ]]; then reads=$(cat "$d/replacement_pod_reads"); echo $((reads+1)) >"$d/replacement_pod_reads"; (( reads < 1 )) && label=''; fi
  printf '{"metadata":{"labels":{"app.kubernetes.io/name":"%s"}},"spec":{"containers":[{"name":"react-agent","image":"%s","env":[{"valueFrom":{"secretKeyRef":{"name":"amiable-secrets"}}}]}]},"status":{"conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"react-agent","imageID":"registry@%s"}]}}\n' "$label" "$REACT_AGENT_RUNNER_REF" "$REACT_AGENT_RUNNER_CHILD_DIGEST"; exit
fi
if [[ "$1 $2" == 'get pods' && "$*" == *'app.kubernetes.io/name=amiable-react-agent'* ]]; then reads=$(cat "$d/selector_reads"); echo $((reads+1)) >"$d/selector_reads"; if (( reads < 1 )); then echo '{"items":[]}'; else echo '{"items":[{"metadata":{"name":"selected-pod"}}]}'; fi; exit; fi
if [[ "$1 $2" == 'get pods' ]]; then echo '{"items":[]}'; exit; fi
if [[ "$1 $2" == 'delete sandbox' ]]; then exit; fi
exit 2
EOF
chmod +x "$tmp/force/kubectl"; force_out="$tmp/force/out"
printf '%s\n' warm-a warm-b react-agent-warm-pool-864gj >"$tmp/force/targets"
PATH="$tmp/force:$PATH" MOCK_FORCE="$tmp/force" FORCE_ROTATE_ALL=true FORCE_ROTATE_NAMES_FILE="$tmp/force/targets" EXPECTED_SANDBOX_TEMPLATE_FILE="$tmp/force/template.json" EXPECTED_SANDBOX_NETWORK_POLICY_FILE="$tmp/force/policy.json" GITHUB_OUTPUT="$force_out" EXPECTED_WARM_REPLICAS=2 ROTATION_SLEEP_SECONDS=0 ROTATION_TIMEOUT_SECONDS=20 REACT_AGENT_RUNNER_REF=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc REACT_AGENT_RUNNER_CHILD_DIGEST=sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee .github/scripts/rotate-warm-sandboxes.sh >/dev/null
[[ $(grep -c 'delete sandbox warm-' "$tmp/force/log") == 2 ]]
if grep -q 'delete sandbox react-agent-warm-pool-864gj' "$tmp/force/log"; then exit 1; fi
mapfile -t delete_events < <(grep -n 'delete sandbox warm-' "$tmp/force/log")
first_deleted=$(awk '{print $3}' <<<"${delete_events[0]}")
first_replacement_ready=$(grep -n "get pod pod-replacement-${first_deleted#warm-}" "$tmp/force/log" | head -1 | cut -d: -f1)
second_delete=${delete_events[1]%%:*}
(( first_replacement_ready < second_delete ))
(( $(cat "$tmp/force/replacement_a_reads") >= 2 ))
(( $(cat "$tmp/force/replacement_pod_reads") >= 2 ))
(( $(cat "$tmp/force/selector_reads") >= 2 ))
PATH="$tmp/force:$PATH" MOCK_FORCE="$tmp/force" MOCK_FORCE_POLICY_ABSENT=true EXPECTED_SANDBOX_TEMPLATE_FILE="$tmp/force/template.json" EXPECTED_SANDBOX_NETWORK_POLICY_FILE="$tmp/force/policy-absent.json" GITHUB_OUTPUT=/dev/null EXPECTED_WARM_REPLICAS=2 ROTATION_SLEEP_SECONDS=0 ROTATION_TIMEOUT_SECONDS=5 REACT_AGENT_RUNNER_REF=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc REACT_AGENT_RUNNER_CHILD_DIGEST=sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee .github/scripts/rotate-warm-sandboxes.sh >/dev/null

# Rollback child resolution supports indexes and ordinary linux/amd64 manifests.
cat >"$tmp/crane" <<'EOF'
#!/usr/bin/env bash
if [[ "$1" == manifest ]]; then
  case ${MANIFEST_SCENARIO:?} in index) echo '{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","platform":{"os":"linux","architecture":"amd64"}}]}' ;; single) echo '{"mediaType":"application/vnd.docker.distribution.manifest.v2+json"}' ;; singleoci) echo '{"mediaType":"application/vnd.oci.image.manifest.v1+json"}' ;; duplicate) echo '{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","platform":{"os":"linux","architecture":"amd64"}},{"digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","platform":{"os":"linux","architecture":"amd64"}}]}' ;; esac
elif [[ "$1" == config ]]; then echo "{\"os\":\"${CONFIG_OS:-linux}\",\"architecture\":\"amd64\"}"; fi
EOF
chmod +x "$tmp/crane"; parent=ghcr.io/mmjsmohit/react-agent-runner@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
[[ $(PATH="$tmp:$PATH" MANIFEST_SCENARIO=index .github/scripts/resolve-platform-child.sh "$parent") == sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ]]
[[ $(PATH="$tmp:$PATH" MANIFEST_SCENARIO=single .github/scripts/resolve-platform-child.sh "$parent") == sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ]]
[[ $(PATH="$tmp:$PATH" MANIFEST_SCENARIO=singleoci .github/scripts/resolve-platform-child.sh "$parent") == sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ]]
if PATH="$tmp:$PATH" MANIFEST_SCENARIO=duplicate .github/scripts/resolve-platform-child.sh "$parent" >/dev/null 2>&1; then exit 1; fi
if PATH="$tmp:$PATH" MANIFEST_SCENARIO=single CONFIG_OS=windows .github/scripts/resolve-platform-child.sh "$parent" >/dev/null 2>&1; then exit 1; fi
if PATH="$tmp:$PATH" MANIFEST_SCENARIO=single .github/scripts/resolve-platform-child.sh ghcr.io/mmjsmohit/react-agent-runner@sha256:bad >/dev/null 2>&1; then exit 1; fi

# Static behavioral contracts protect original status and partial rollback paths.
# shellcheck disable=SC2016
grep -q 'preserve-original-status.sh "$original"' .github/scripts/deploy-production.sh
grep -q 'restore-cloudflare-dns.sh' .github/scripts/rollback-production.sh
grep -q 'restore-managed-resources.sh' .github/scripts/rollback-production.sh
grep -q 'rollout restart deployment/llm-proxy-deployment' .github/scripts/rollback-production.sh

# Partial Kubernetes resource rollback restores prior objects and deletes only
# resources that this deployment created.
mkdir "$tmp/resources"; echo '{"absent":true,"kind":"ingress","name":"sandbox-router","namespace":"default"}' >"$tmp/resources/00.json"
echo '{"apiVersion":"v1","kind":"Service","metadata":{"name":"sandbox-router-svc","namespace":"default","resourceVersion":"old"},"spec":{"type":"LoadBalancer"}}' >"$tmp/resources/01.json"
cat >"$tmp/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${MOCK_LOG:?}"
exit 0
EOF
chmod +x "$tmp/kubectl"; : >"$tmp/resource.log"
PATH="$tmp:$PATH" MOCK_LOG="$tmp/resource.log" RUNNER_TEMP="$tmp" .github/scripts/restore-managed-resources.sh "$tmp/resources"
grep -q 'delete ingress sandbox-router --ignore-not-found -n default' "$tmp/resource.log"
grep -q 'apply -f' "$tmp/resource.log"

# DNS rollback is behavioral: remove current values for all three names and
# recreate exactly the captured pre-deploy records.
cat >"$tmp/curl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${MOCK_CURL_LOG:?}"
case " $* " in *' -X DELETE '*) echo '{"success":true}';; *' -X PATCH '*) echo '{"success":true}';; *' -X POST '*) echo '{"success":true}';; *) echo '{"result":[{"id":"current-id"}],"success":true}';; esac
EOF
chmod +x "$tmp/curl"
cat >"$tmp/dns.json" <<'EOF'
[{"name":"router.example.com","records":[]},{"name":"*.5000.router.example.com","records":[{"type":"A","name":"*.5000.router.example.com","content":"192.0.2.1","ttl":300,"proxied":false,"comment":"keep me","tags":["owner:platform"],"settings":{"ipv4_only":true}}]},{"name":"*.3000.router.example.com","records":[]}]
EOF
: >"$tmp/curl.log"
PATH="$tmp:$PATH" MOCK_CURL_LOG="$tmp/curl.log" RUNNER_TEMP="$tmp" CLOUDFLARE_API_TOKEN=test CLOUDFLARE_ZONE_ID=zone .github/scripts/restore-cloudflare-dns.sh "$tmp/dns.json"
[[ $(grep -c -- '-X DELETE' "$tmp/curl.log") == 2 ]]
[[ $(grep -c -- '-X PATCH' "$tmp/curl.log") == 1 ]]
grep -q 'keep me' "$tmp/curl.log"; grep -q 'owner:platform' "$tmp/curl.log"; grep -q 'ipv4_only' "$tmp/curl.log"

# Forward DNS reconciliation PATCHes routing fields only, preserving existing
# comment/tags/settings by omission rather than replacing the record.
cat >"$tmp/curl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${MOCK_CURL_LOG:?}"
if [[ "$*" == *'/zones/zone' ]]; then echo '{"success":true,"result":{"name":"example.com"}}'
elif [[ "$*" == *'/dns_records?'* ]]; then echo '{"success":true,"result":[{"id":"record-id","type":"A","name":"router.example.com","content":"192.0.2.1","comment":"keep","tags":["owner:test"],"settings":{"ipv4_only":true}}]}'
else echo '{"success":true,"result":{"proxied":false}}'; fi
EOF
chmod +x "$tmp/curl"; : >"$tmp/upsert.log"
PATH="$tmp:$PATH" MOCK_CURL_LOG="$tmp/upsert.log" RUNNER_TEMP="$tmp" CLOUDFLARE_API_TOKEN=test CLOUDFLARE_ZONE_ID=zone CLOUDFLARE_ZONE_NAME=example.com ROUTER_DOMAIN=router.example.com DNS_TTL=300 .github/scripts/upsert-cloudflare-dns.sh A 192.0.2.44 >/dev/null
[[ $(grep -c -- '-X PATCH' "$tmp/upsert.log") == 3 ]]
if grep -- '-X PATCH' "$tmp/upsert.log" | grep -Eq 'comment|tags|settings'; then exit 1; fi

# Secret rollback uses exact replace/read-back, forces the proxy restart, and
# invokes warm rotation when amiable-secrets changed.
mkdir "$tmp/secret-store" "$tmp/rollback-resources"; : >"$tmp/rollback-dns.json"; : >"$tmp/rollback.log"
cat >"$tmp/amiable-old.json" <<'EOF'
{"apiVersion":"v1","kind":"Secret","metadata":{"name":"amiable-secrets","namespace":"default","resourceVersion":"old"},"data":{"llm-api-key":"YQ==","r2-access-key":"Yg==","r2-bucket":"Yw==","r2-endpoint":"ZA==","r2-region":"ZQ==","r2-secret-key":"Zg==","sandbox-bind-secret":"aA=="}}
EOF
cat >"$tmp/cf-old.json" <<'EOF'
{"apiVersion":"v1","kind":"Secret","metadata":{"name":"cloudflare-api-token","namespace":"cert-manager","resourceVersion":"old"},"data":{"api-token":"Zw=="}}
EOF
cp "$tmp/amiable-old.json" "$tmp/secret-store/default_amiable-secrets.json"; cp "$tmp/cf-old.json" "$tmp/secret-store/cert-manager_cloudflare-api-token.json"
cat >"$tmp/rollback-state.json" <<'EOF'
{"amiable_changed":true,"runner_changed":false,"template_changed":true,"react_agent_runner_ref":"ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","react_agent_runner_child_digest":"sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
EOF
cat >"$tmp/kubectl" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
echo "$*" >>"${MOCK_LOG:?}"
if [[ "$1 $2" == 'get secret' ]]; then n=$3; ns=default; for ((i=4;i<=$#;i++)); do [[ "${!i}" == -n ]] && { ((i+=1)); ns=${!i}; }; done; cat "$MOCK_STORE/${ns}_${n}.json"; exit; fi
if [[ "$1 $2" == 'get sandboxtemplate' ]]; then echo '{"apiVersion":"agents.x-k8s.io/v1alpha1","kind":"SandboxTemplate","metadata":{"name":"react-agent-template","namespace":"default"},"spec":{"networkPolicyManagement":"Unmanaged","podTemplate":{"metadata":{"labels":{"app.kubernetes.io/name":"amiable-react-agent"}},"spec":{"dnsPolicy":"ClusterFirst"}}}}'; exit; fi
if [[ "$1 $2" == 'get networkpolicy' ]]; then if [[ ${MOCK_POLICY_ABSENT:-false} == true ]]; then echo 'Error from server (NotFound): networkpolicies.networking.k8s.io "amiable-react-agent-network-policy" not found' >&2; exit 1; fi; echo '{"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"amiable-react-agent-network-policy","namespace":"default"},"spec":{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"amiable-react-agent"}},"policyTypes":["Ingress","Egress"],"ingress":[],"egress":[]}}'; exit; fi
if [[ "$1" == replace ]]; then f=$3; ns=$(jq -r '.metadata.namespace' "$f"); n=$(jq -r '.metadata.name' "$f"); cp "$f" "$MOCK_STORE/${ns}_${n}.json"; exit; fi
exit 0
EOF
cat >"$tmp/rotate-ok" <<'EOF'
#!/usr/bin/env bash
echo "rotate force=${FORCE_ROTATE_ALL:-false} targets=$(cat "${FORCE_ROTATE_NAMES_FILE:-/dev/null}" 2>/dev/null) template=$(jq -cS . "${EXPECTED_SANDBOX_TEMPLATE_FILE:?}") policy=$(jq -cS . "${EXPECTED_SANDBOX_NETWORK_POLICY_FILE:?}")" >>"${MOCK_LOG:?}"
EOF
cat >"$tmp/capture-ok" <<'EOF'
#!/usr/bin/env bash
echo warm-before >"$1"
EOF
chmod +x "$tmp/kubectl" "$tmp/rotate-ok" "$tmp/capture-ok"
PATH="$tmp:$PATH" MOCK_LOG="$tmp/rollback.log" MOCK_STORE="$tmp/secret-store" RUNNER_TEMP="$tmp" ROLLBACK_CAPTURE_COMMAND="$tmp/capture-ok" ROLLBACK_ROTATE_COMMAND="$tmp/rotate-ok" .github/scripts/rollback-production.sh "$tmp/rollback-state.json" "$tmp/amiable-old.json" "$tmp/cf-old.json" "$tmp/rollback-resources" "$tmp/rollback-dns.json" >/dev/null
grep -q 'rollout restart deployment/llm-proxy-deployment' "$tmp/rollback.log"
grep -Fq 'rotate force=true targets=warm-before template={"apiVersion":"agents.x-k8s.io/v1alpha1","kind":"SandboxTemplate"' "$tmp/rollback.log"
grep -Fq '"networkPolicyManagement":"Unmanaged"' "$tmp/rollback.log"
grep -Fq 'policy={"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy"' "$tmp/rollback.log"

# A failure before the mutating apply retains template_changed=false. Rollback
# may restore captured resources, but must not force a warm-pool recycle.
jq '.amiable_changed=false | .template_changed=false' "$tmp/rollback-state.json" >"$tmp/pre-apply-state.json"
cat >"$tmp/rotate-must-not-run" <<'EOF'
#!/usr/bin/env bash
echo unexpected-rotation >>"${MOCK_LOG:?}"
exit 99
EOF
chmod +x "$tmp/rotate-must-not-run"; : >"$tmp/pre-apply-rollback.log"
PATH="$tmp:$PATH" MOCK_LOG="$tmp/pre-apply-rollback.log" MOCK_STORE="$tmp/secret-store" RUNNER_TEMP="$tmp" ROLLBACK_CAPTURE_COMMAND="$tmp/capture-ok" ROLLBACK_ROTATE_COMMAND="$tmp/rotate-must-not-run" .github/scripts/rollback-production.sh "$tmp/pre-apply-state.json" "$tmp/amiable-old.json" "$tmp/cf-old.json" "$tmp/rollback-resources" "$tmp/rollback-dns.json" >/dev/null
if grep -q 'unexpected-rotation' "$tmp/pre-apply-rollback.log"; then exit 1; fi

# Initial rollout rollback may restore the standalone policy to an absent prior
# state. Preserve that as an explicit expected-state file for forced rotation.
jq '.amiable_changed=false | .template_changed=true' "$tmp/rollback-state.json" >"$tmp/absent-policy-state.json"
: >"$tmp/absent-policy-rollback.log"
PATH="$tmp:$PATH" MOCK_POLICY_ABSENT=true MOCK_LOG="$tmp/absent-policy-rollback.log" MOCK_STORE="$tmp/secret-store" RUNNER_TEMP="$tmp" ROLLBACK_CAPTURE_COMMAND="$tmp/capture-ok" ROLLBACK_ROTATE_COMMAND="$tmp/rotate-ok" .github/scripts/rollback-production.sh "$tmp/absent-policy-state.json" "$tmp/amiable-old.json" "$tmp/cf-old.json" "$tmp/rollback-resources" "$tmp/rollback-dns.json" >/dev/null
grep -Fq 'policy={"absent":true,"kind":"networkpolicy","name":"amiable-react-agent-network-policy","namespace":"default"}' "$tmp/absent-policy-rollback.log"

grep -q 'FORCE_ROTATE_ALL=true FORCE_ROTATE_NAMES_FILE=' .github/scripts/deploy-production.sh
grep -q 'template_changed:false' .github/scripts/deploy-production.sh
grep -q 'live_template_spec=.*kubectl get sandboxtemplate' .github/scripts/deploy-production.sh
grep -q 'app.kubernetes.io/name=react-agent-template -o json' .github/scripts/deploy-production.sh
template_state_line=$(grep -n "'.template_changed=\$t'" .github/scripts/deploy-production.sh | cut -d: -f1)
# Match the literal variable reference in the deployment script.
# shellcheck disable=SC2016
mutating_apply_line=$(grep -n 'kubectl apply -f "$rendered"' .github/scripts/deploy-production.sh | cut -d: -f1)
(( template_state_line < mutating_apply_line ))
rollback_capture_line=$(grep -n 'ROLLBACK_CAPTURE_COMMAND' .github/scripts/rollback-production.sh | head -1 | cut -d: -f1)
rollback_restore_line=$(grep -n 'restore-managed-resources.sh' .github/scripts/rollback-production.sh | head -1 | cut -d: -f1)
# Match the literal variable reference in the script.
# shellcheck disable=SC2016
rollback_rotate_line=$(grep -n 'FORCE_ROTATE_NAMES_FILE="$rollback_targets"' .github/scripts/rollback-production.sh | head -1 | cut -d: -f1)
(( rollback_capture_line < rollback_restore_line && rollback_restore_line < rollback_rotate_line ))

# The live smoke test must adopt a pre-existing warm Sandbox without env-based
# cold-start semantics and prove WarmPool -> SandboxClaim owner transfer.
if grep -q '^  env:' .github/scripts/verify-live-sandbox.sh; then exit 1; fi
grep -q 'warm_names' .github/scripts/verify-live-sandbox.sh
grep -q 'kind=="SandboxClaim"' .github/scripts/verify-live-sandbox.sh
grep -q 'kind!="SandboxWarmPool"' .github/scripts/verify-live-sandbox.sh
grep -q 'trap cleanup EXIT' .github/scripts/verify-live-sandbox.sh
grep -q "dnsPolicy}') == ClusterFirst" .github/scripts/verify-live-sandbox.sh
grep -q 'llm-proxy-svc.default.svc.cluster.local' .github/scripts/verify-live-sandbox.sh
grep -q 'net.connect({host:"kubernetes.default.svc",port:443})' .github/scripts/verify-live-sandbox.sh
grep -q '/api/v1/conversation' .github/scripts/verify-live-sandbox.sh
cat >"$tmp/rollback-fails" <<'EOF'
#!/usr/bin/env bash
exit 9
EOF
chmod +x "$tmp/rollback-fails"
set +e; .github/scripts/preserve-original-status.sh 37 "$tmp/rollback-fails" >/dev/null 2>&1; preserved=$?; set -e
[[ "$preserved" == 37 ]]
# Runtime digest acceptance: containerd reports the pulled parent index digest, other
# runtimes the resolved linux/amd64 child digest. Rotation and production verification
# accept either exact digest, bare or repository-qualified, and reject anything else.
parent_ref=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
parent_digest=sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
child_digest=sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
other_digest=sha256:1111111111111111111111111111111111111111111111111111111111111111
mkdir "$tmp/digest"
cat >"$tmp/digest/kubectl" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
sandbox='{"metadata":{"name":"warm-1","ownerReferences":[{"uid":"pool-uid","kind":"SandboxWarmPool","name":"react-agent-warm-pool"}]},"status":{"podName":"pod-warm-1"}}'
case "$1 $2" in
  'get sandboxwarmpool') echo '{"metadata":{"uid":"pool-uid"}}' ;;
  'get sandboxes') echo "{\"items\":[$sandbox]}" ;;
  'get sandbox') echo "$sandbox" ;;
  'get pods') echo '{"items":[]}' ;;
  'get pod') printf '{"spec":{"containers":[{"name":"react-agent","image":"%s","env":[{"valueFrom":{"secretKeyRef":{"name":"amiable-secrets"}}}]}]},"status":{"conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"react-agent","imageID":"%s"}]}}\n' "${MOCK_SPEC_IMAGE:-$REACT_AGENT_RUNNER_REF}" "${MOCK_IMAGE_ID:?}" ;;
  *) exit 2 ;;
esac
EOF
chmod +x "$tmp/digest/kubectl"
rotate_with_image_id() {
  PATH="$tmp/digest:$PATH" MOCK_IMAGE_ID="$1" MOCK_SPEC_IMAGE="${2:-$parent_ref}" GITHUB_OUTPUT=/dev/null EXPECTED_WARM_REPLICAS=1 \
    ROTATION_SLEEP_SECONDS=0 ROTATION_TIMEOUT_SECONDS=2 \
    REACT_AGENT_RUNNER_REF="$parent_ref" REACT_AGENT_RUNNER_CHILD_DIGEST="$child_digest" \
    .github/scripts/rotate-warm-sandboxes.sh >/dev/null 2>&1
}
rotate_with_image_id "ghcr.io/mmjsmohit/react-agent-runner@$parent_digest"
rotate_with_image_id "ghcr.io/mmjsmohit/react-agent-runner@$child_digest"
rotate_with_image_id "$child_digest"
if rotate_with_image_id "ghcr.io/mmjsmohit/react-agent-runner@$other_digest"; then exit 1; fi
# A digest that merely embeds an expected one is not an expected digest.
if rotate_with_image_id "$parent_digest"extra; then exit 1; fi
if rotate_with_image_id "sha256:${child_digest#sha256:}extra"; then exit 1; fi
# The spec image pin stays authoritative even when the runtime digest matches.
if rotate_with_image_id "$parent_digest" "ghcr.io/mmjsmohit/react-agent-runner@$other_digest"; then exit 1; fi

sed -n '/^verify_runtime_digest()/,/^}/p' .github/scripts/verify-production.sh >"$tmp/digest/verify_fn.sh"
cat >"$tmp/digest/verify-case.sh" <<'EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
die() { printf 'verify-production: %s\n' "$*" >&2; exit 1; }
kubectl() { echo "${MOCK_PODS:?}"; }
# shellcheck source=/dev/null
source "${VERIFY_FN:?}"
verify_runtime_digest app=llm-proxy llm-proxy "${MOCK_REF:?}" "${MOCK_CHILD:?}"
EOF
chmod +x "$tmp/digest/verify-case.sh"
pod_json() { printf '{"spec":{"containers":[{"name":"llm-proxy","image":"%s"}]},"status":{"conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[%s]}}' "${2:-$parent_ref}" "$1"; }
status_json() { printf '{"name":"llm-proxy","imageID":"%s"}' "$1"; }
verify_pods() {
  MOCK_REF="$parent_ref" MOCK_CHILD="$child_digest" MOCK_PODS="{\"items\":[$1]}" VERIFY_FN="$tmp/digest/verify_fn.sh" \
    "$tmp/digest/verify-case.sh" >/dev/null 2>&1
}
verify_with_image_id() { verify_pods "$(pod_json "$(status_json "$1")" "${2:-}")"; }
verify_with_image_id "ghcr.io/mmjsmohit/react-agent-runner@$parent_digest"
verify_with_image_id "ghcr.io/mmjsmohit/react-agent-runner@$child_digest"
verify_with_image_id "$parent_digest"
if verify_with_image_id "ghcr.io/mmjsmohit/react-agent-runner@$other_digest"; then exit 1; fi
if verify_with_image_id "$parent_digest"extra; then exit 1; fi
if verify_with_image_id "$child_digest"extra; then exit 1; fi
if verify_with_image_id "$parent_digest" "ghcr.io/mmjsmohit/react-agent-runner@$other_digest"; then exit 1; fi
# Every Pod must satisfy the check, and exactly one matching container status must exist.
if verify_pods "$(pod_json "$(status_json "$parent_digest")"),$(pod_json "$(status_json "$other_digest")")"; then exit 1; fi
if verify_pods "$(pod_json '')"; then exit 1; fi
if verify_pods "$(pod_json "$(status_json "$parent_digest"),$(status_json "$child_digest")")"; then exit 1; fi

printf 'Review behavioral mocks passed.\n'
