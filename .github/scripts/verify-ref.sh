#!/usr/bin/env bash
set -Eeuo pipefail

die() { printf 'verify-ref: %s\n' "$*" >&2; exit 1; }
output() { if [[ -n "${GITHUB_OUTPUT:-}" ]]; then printf '%s=%s\n' "$1" "$2" >>"$GITHUB_OUTPUT"; else printf '%s=%s\n' "$1" "$2"; fi; }

ref=${1:?usage: verify-ref.sh <40-char-sha|sha-40-char-sha|v-tag>}
remote=${VERIFY_REMOTE:-origin}

git fetch --no-tags "$remote" '+refs/heads/main:refs/remotes/origin/main'
git fetch --force "$remote" '+refs/tags/*:refs/tags/*'

release_tag=
case "$ref" in
  sha-*) commit=${ref#sha-} ;;
  v*)
    release_tag=$ref
    git check-ref-format "refs/tags/$release_tag" >/dev/null 2>&1 || die "invalid release tag"
    git show-ref --verify --quiet "refs/tags/$release_tag" || die "release tag does not exist"
    commit=$(git rev-parse --verify "refs/tags/$release_tag^{}")
    [[ $(git cat-file -t "$commit") == commit ]] || die "release tag does not dereference to a commit"
    ;;
  *) commit=$ref ;;
esac

[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || die "reference must resolve to a full lowercase 40-character commit SHA"
git cat-file -e "$commit^{commit}" 2>/dev/null || die "commit is not present in fetched history"
git merge-base --is-ancestor "$commit" refs/remotes/origin/main || die "resolved commit is not reachable from protected main"

output resolved_commit "$commit"
output sha_tag "sha-$commit"
output release_tag "$release_tag"
