#!/usr/bin/env bash
set -Eeuo pipefail
die() { printf 'rotate-warm-sandboxes: %s\n' "$*" >&2; exit 1; }
namespace=${SANDBOX_NAMESPACE:-default}; pool=${WARM_POOL_NAME:-react-agent-warm-pool}
expected=${EXPECTED_WARM_REPLICAS:-2}; timeout=${ROTATION_TIMEOUT_SECONDS:-900}; pause=${ROTATION_SLEEP_SECONDS:-5}
min_ready_before_delete=${MIN_READY_BEFORE_DELETE:-2}
[[ "$expected" =~ ^[1-9][0-9]*$ && "$min_ready_before_delete" =~ ^[2-9][0-9]*$ ]] || die "EXPECTED_WARM_REPLICAS must be positive and MIN_READY_BEFORE_DELETE must be at least 2"
expected_image=${REACT_AGENT_RUNNER_REF:?}; expected_child=${REACT_AGENT_RUNNER_CHILD_DIGEST:?}
[[ "$expected_image" =~ @sha256:[0-9a-f]{64}$ && "$expected_child" =~ ^sha256:[0-9a-f]{64}$ ]] || die "invalid expected runner digests"
# containerd reports the pulled parent index digest, other runtimes the resolved amd64 child; both are verified, so accept either exact digest in bare or repo-qualified form.
expected_parent=${expected_image##*@}
digest_matches() { local id=${1##*@}; [[ "$id" == "$expected_parent" || "$id" == "$expected_child" ]]; }
expected_template_file=${EXPECTED_SANDBOX_TEMPLATE_FILE:-}
expected_policy_file=${EXPECTED_SANDBOX_NETWORK_POLICY_FILE:-}
verify_template=false
if [[ -n "$expected_template_file" || -n "$expected_policy_file" ]]; then
  [[ -s "$expected_template_file" && -s "$expected_policy_file" ]] || die "expected template and NetworkPolicy files are both required"
  expected_spec=$(jq -cS '.spec' "$expected_template_file")
  expected_pod_template=$(jq -cS '.spec.podTemplate' "$expected_template_file")
  expected_pod_label=$(jq -r '.spec.podTemplate.metadata.labels["app.kubernetes.io/name"]//empty' "$expected_template_file")
  expected_policy_absent=$(jq -r '.absent//false' "$expected_policy_file")
  if [[ "$expected_policy_absent" == true ]]; then
    expected_policy_spec=
  else
    expected_policy_spec=$(jq -cS '.spec' "$expected_policy_file")
    [[ "$expected_pod_label" == amiable-react-agent ]] || die "expected template lacks the Amiable Pod label"
  fi
  verify_template=true
fi
if [[ "$verify_template" == true ]]; then
  # The Sandbox controller hardens every generated Pod by materializing
  # automountServiceAccountToken=false on Sandbox.spec.podTemplate.spec even
  # when that field is omitted from the API-defaulted SandboxTemplate spec.
  # Normalize that controller-owned default before comparing revisions.
  expected_pod_template=$(jq -cS '.spec |= (. + {automountServiceAccountToken:(.automountServiceAccountToken//false)})' <<<"$expected_pod_template")
  # Sandbox/WarmPool controllers add revision and autoscaler metadata to each
  # materialized Sandbox. Compare only Amiable-owned pod-template metadata.
  expected_pod_template=$(jq -cS 'del(.metadata.annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"]) | if (.metadata.annotations//{}|length)==0 then del(.metadata.annotations) else . end | .metadata.labels |= with_entries(select(.key | startswith("agents.x-k8s.io/") | not))' <<<"$expected_pod_template")
fi
template_revision_current() {
  local live policy selected
  [[ "$verify_template" == true ]] || return 0
  live=$(kubectl get sandboxtemplate react-agent-template -n "$namespace" -o json 2>/dev/null | jq -cS '.spec') || return 1
  [[ "$live" == "$expected_spec" ]] || return 1
  if [[ "$expected_policy_absent" == true ]]; then
    if kubectl get networkpolicy amiable-react-agent-network-policy -n "$namespace" -o json >/dev/null 2>&1; then
      return 1
    fi
    return
  fi
  policy=$(kubectl get networkpolicy amiable-react-agent-network-policy -n "$namespace" -o json 2>/dev/null | jq -cS '.spec') || return 1
  [[ "$policy" == "$expected_policy_spec" ]] || return 1
  selected=$(kubectl get pods -n "$namespace" -l app.kubernetes.io/name="$expected_pod_label" -o json 2>/dev/null | jq '.items|length') || return 1
  (( selected > 0 ))
}
pool_uid=$(kubectl get sandboxwarmpool "$pool" -n "$namespace" -o json | jq -r '.metadata.uid')
[[ -n "$pool_uid" && "$pool_uid" != null ]] || die "warm pool UID unavailable"
is_pool_unclaimed() { jq -e --arg u "$pool_uid" --arg p "$pool" 'any(.metadata.ownerReferences[]?;.uid==$u and .kind=="SandboxWarmPool" and .name==$p) and all(.metadata.ownerReferences[]?;.kind!="SandboxClaim") and ([((.metadata.annotations//{})+(.metadata.labels//{}))|to_entries[]|select((.key|ascii_downcase|contains("claim")) and (.value|tostring|length>0))]|length==0)' >/dev/null; }
pod_for() { local s=$1 n; n=$(jq -r '.status.podName//.status.podRef.name//empty' <<<"$s"); [[ -n "$n" ]] || n=$(kubectl get pods -n "$namespace" -o json | jq -r --arg n "$(jq -r '.metadata.name' <<<"$s")" '.items[]|select(any(.metadata.ownerReferences[]?;.kind=="Sandbox" and .name==$n))|.metadata.name' | head -1); [[ -n "$n" ]] && kubectl get pod "$n" -n "$namespace" -o json 2>/dev/null; }
ready_pool_members() {
  local all n fresh pod ready=0
  all=$(kubectl get sandboxes -n "$namespace" -o json) || return 1
  while read -r n; do
    fresh=$(kubectl get sandbox "$n" -n "$namespace" -o json 2>/dev/null) || continue
    is_pool_unclaimed <<<"$fresh" || continue
    pod=$(pod_for "$fresh" || true)
    [[ -n "$pod" ]] || continue
    if jq -e 'any(.status.conditions[]?;.type=="Ready" and .status=="True")' <<<"$pod" >/dev/null; then
      ((ready+=1))
    fi
  done < <(jq -r '.items[].metadata.name' <<<"$all")
  printf '%d\n' "$ready"
}
classify() {
  local s=$1 pod image id sandbox_pod_template
  template_revision_current || { echo provisioning; return; }
  if [[ "$verify_template" == true ]]; then
    sandbox_pod_template=$(jq -cS '.spec.podTemplate | del(.metadata.annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"]) | if (.metadata.annotations//{}|length)==0 then del(.metadata.annotations) else . end | .metadata.labels |= with_entries(select(.key | startswith("agents.x-k8s.io/") | not))' <<<"$s")
    [[ "$sandbox_pod_template" == "$expected_pod_template" ]] || { echo stale; return; }
  fi
  pod=$(pod_for "$s" || true); [[ -n "$pod" ]] || { echo provisioning; return; }
  image=$(jq -r '.spec.containers[]|select(.name=="react-agent")|.image' <<<"$pod")
  id=$(jq -r '.status.containerStatuses[]?|select(.name=="react-agent")|.imageID' <<<"$pod")
  if [[ "$verify_template" == true && "$expected_policy_absent" != true ]] && [[ $(jq -r '.metadata.labels["app.kubernetes.io/name"]//empty' <<<"$pod") != "$expected_pod_label" ]]; then echo stale; return; fi
  if [[ "$image" != "$expected_image" ]]; then echo stale
  elif digest_matches "$id" && jq -e 'any(.status.conditions[]?;.type=="Ready" and .status=="True")' <<<"$pod" >/dev/null && jq -e '[.spec.containers[]|select(.name=="react-agent")|.env[]?.valueFrom.secretKeyRef.name]|index("amiable-secrets")!=null' <<<"$pod" >/dev/null; then echo current
  else echo provisioning
  fi
}
wait_replacement() {
  local before=$1 deadline=$2 all n fresh
  while (( SECONDS < deadline )); do
    all=$(kubectl get sandboxes -n "$namespace" -o json)
    while read -r n; do
      grep -Fxq "$n" <<<"$before" && continue
      fresh=$(kubectl get sandbox "$n" -n "$namespace" -o json 2>/dev/null) || continue
      is_pool_unclaimed <<<"$fresh" || continue
      [[ $(classify "$fresh") == current ]] && { echo "$n"; return; }
    done < <(jq -r '.items[].metadata.name' <<<"$all")
    sleep "$pause"
  done
  return 1
}
force=${FORCE_ROTATE_ALL:-false}; [[ "$force" == true || "$force" == false ]] || die "FORCE_ROTATE_ALL must be true or false"
declare -A pending=()
if [[ "$force" == true ]]; then
  if [[ -n "${FORCE_ROTATE_NAMES_FILE:-}" ]]; then
    [[ -f "$FORCE_ROTATE_NAMES_FILE" ]] || die "FORCE_ROTATE_NAMES_FILE does not exist"
    while read -r n; do [[ -n "$n" ]] && pending["$n"]=1; done <"$FORCE_ROTATE_NAMES_FILE"
  else
    initial=$(kubectl get sandboxes -n "$namespace" -o json)
    while read -r n; do
      fresh=$(kubectl get sandbox "$n" -n "$namespace" -o json 2>/dev/null) || continue
      is_pool_unclaimed <<<"$fresh" && pending["$n"]=1
    done < <(jq -r '.items[].metadata.name' <<<"$initial")
  fi
fi
deadline=$((SECONDS+timeout)); removed=(); replacements=()
while (( SECONDS < deadline )); do
  all=$(kubectl get sandboxes -n "$namespace" -o json); current=0; provisioning=0; stale=
  while read -r n; do
    fresh=$(kubectl get sandbox "$n" -n "$namespace" -o json 2>/dev/null) || continue
    is_pool_unclaimed <<<"$fresh" || continue
    class=$(classify "$fresh")
    case "$class" in current) ((current+=1)) ;; provisioning) ((provisioning+=1)) ;; esac
    if [[ -n "${pending[$n]:-}" ]]; then
      [[ "$class" != provisioning && -z "$stale" ]] && stale=$n
    elif [[ "$force" == false && "$class" == stale && -z "$stale" ]]; then stale=$n
    fi
  done < <(jq -r '.items[].metadata.name' <<<"$all")
  if [[ "$force" == true ]]; then
    for n in "${!pending[@]}"; do
      fresh=$(kubectl get sandbox "$n" -n "$namespace" -o json 2>/dev/null) || { unset 'pending[$n]'; continue; }
      if ! is_pool_unclaimed <<<"$fresh"; then printf 'Skipping forced target %s after claim/ownership transfer.\n' "$n"; unset 'pending[$n]'; fi
    done
  fi
  if (( current >= expected )) && { [[ "$force" == false ]] || (( ${#pending[@]} == 0 )); }; then
    removed_csv=$(IFS=,; echo "${removed[*]}"); replacements_csv=$(IFS=,; echo "${replacements[*]}")
    [[ -n "${GITHUB_OUTPUT:-}" ]] && printf 'removed=%s\nreplacements=%s\n' "$removed_csv" "$replacements_csv" >>"$GITHUB_OUTPUT"
    printf 'Warm pool current=%d removed=%s replacements=%s\n' "$current" "$removed_csv" "$replacements_csv"; exit 0
  fi
  if [[ -n "$stale" ]]; then
    before=$(jq -r '.items[].metadata.name' <<<"$all" | sort)
    fresh=$(kubectl get sandbox "$stale" -n "$namespace" -o json 2>/dev/null) || continue
    if ! is_pool_unclaimed <<<"$fresh"; then
      printf 'Skipping %s after claim race.\n' "$stale"; unset 'pending[$stale]'; continue
    fi
    class=$(classify "$fresh")
    [[ "$class" != provisioning ]] || continue
    [[ "$force" == true || "$class" == stale ]] || continue
    # Re-list and re-read every pool member at the last possible moment. Count
    # actual Pod Ready conditions independently of image/template classification:
    # deleting is safe only when the pool has enough Ready members to leave one.
    ready_before_delete=$(ready_pool_members || echo 0)
    if (( ready_before_delete < min_ready_before_delete )); then
      printf 'Waiting to delete %s: only %d pool-owned unclaimed Pods are Ready; require %d.\n' "$stale" "$ready_before_delete" "$min_ready_before_delete"
      sleep "$pause"
      continue
    fi
    # The readiness scan takes time, so close the ownership race once more after
    # it and immediately before issuing the destructive request.
    fresh=$(kubectl get sandbox "$stale" -n "$namespace" -o json 2>/dev/null) || continue
    if ! is_pool_unclaimed <<<"$fresh"; then
      printf 'Skipping %s after claim race during readiness check.\n' "$stale"; unset 'pending[$stale]'; continue
    fi
    kubectl delete sandbox "$stale" -n "$namespace" --wait=true --timeout=120s >/dev/null
    removed+=("$stale")
    replacement=$(wait_replacement "$before" "$deadline") || die "exact replacement for $stale did not become current and Ready"
    replacements+=("$replacement")
    unset 'pending[$stale]'
  elif (( provisioning > 0 )); then sleep "$pause"; else sleep "$pause"; fi
done
die "timed out rotating warm Sandboxes"
