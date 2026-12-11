#!/usr/bin/env bash
set -euo pipefail

die() {
  printf '[verify-release-source] ERROR: %s\n' "$*" >&2
  exit 1
}

tag="${1:-}"
expected_commit="${2:-}"
remote="${3:-origin}"
absence_policy="${4:---require-existing}"
checkout_mode="${5:---require-checked-out}"

[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "tag must be vX.Y.Z"
[[ "$expected_commit" =~ ^[0-9a-f]{40}$ ]] || die "expected commit must be a full lowercase SHA"
[[ "$absence_policy" == "--allow-absent" || "$absence_policy" == "--require-existing" ]] ||
  die "absence policy must be --allow-absent or --require-existing"
[[ "$checkout_mode" == "--require-checked-out" || "$checkout_mode" == "--pre-checkout" ]] ||
  die "checkout mode must be --require-checked-out or --pre-checkout"
[[ "${GITHUB_EVENT_NAME:-}" == "workflow_dispatch" ]] || die "releases must be manually dispatched"
[[ "${GITHUB_REF:-}" == "refs/heads/main" ]] || die "release dispatch must select refs/heads/main"
# Optional backport source: a commit off an earlier release tag on origin/main
# whose every commit since that tag is patch-identical to a commit landed on
# origin/main after that tag.
source_commit="${RELEASE_SOURCE_COMMIT:-}"
if [[ -z "$source_commit" ]]; then
  [[ "$checkout_mode" == "--require-checked-out" ]] || die "--pre-checkout is only valid with RELEASE_SOURCE_COMMIT"
  [[ "${GITHUB_SHA:-}" == "$expected_commit" ]] || die "GITHUB_SHA does not match the reviewed release commit"
else
  [[ "$source_commit" =~ ^[0-9a-f]{40}$ ]] || die "source commit must be a full lowercase SHA"
  [[ "$source_commit" == "$expected_commit" ]] || die "checked-out commit is not the requested source commit"
  [[ "$absence_policy" == "--require-existing" ]] || die "a backport release needs its tag pushed first"
fi

git fetch --quiet --no-tags "$remote" \
  refs/heads/main:refs/remotes/origin/main || die "could not refresh origin/main"

head_commit="$(git rev-parse HEAD)"
main_commit="$(git rev-parse refs/remotes/origin/main)"
if [[ "$checkout_mode" == "--require-checked-out" ]]; then
  [[ "$head_commit" == "$expected_commit" ]] || die "checked-out HEAD differs from the reviewed release commit"
else
  [[ "${GITHUB_SHA:-}" == "$head_commit" ]] || die "GITHUB_SHA does not match the trusted dispatch checkout"
fi

bash "$(dirname "$0")/verify-release-tag-target.sh" \
  "$tag" "$expected_commit" "$remote" "$absence_policy"

if [[ -n "$source_commit" ]]; then
  git fetch --quiet --no-tags "$remote" "refs/tags/$tag" ||
    die "could not fetch release tag $tag from $remote"
  git cat-file -e "$expected_commit^{commit}" 2>/dev/null ||
    die "backport source commit $expected_commit is not available locally"
  release_tag_commits="$(git ls-remote --tags "$remote" 'refs/tags/v*' |
    awk -v own="refs/tags/$tag" '$2 ~ /^refs\/tags\/v[0-9]+\.[0-9]+\.[0-9]+(\^\{\})?$/ && $2 != own && $2 != own "^{}" { print $1 }')"
  commit="$expected_commit"
  backport_commits=()
  until grep -qxF "$commit" <<<"$release_tag_commits"; do
    [[ "${#backport_commits[@]}" -lt 20 ]] || die "backport source is not within 20 commits of a release tag"
    parents="$(git rev-list --parents -n 1 "$commit" | awk '{ print NF - 1 }')"
    [[ "$parents" == 1 ]] || die "backport commit $commit is not a single-parent commit"
    backport_commits+=("$commit")
    commit="$(git rev-parse "$commit^")"
  done
  base_commit="$commit"
  backported="${#backport_commits[@]}"
  [[ "$backported" -gt 0 ]] || die "backport source is itself a release tag commit"
  git merge-base --is-ancestor "$base_commit" refs/remotes/origin/main ||
    die "backport base release tag commit $base_commit is not on origin/main"
  main_patch_ids="$(git log -p "$base_commit..refs/remotes/origin/main" | git patch-id --stable | awk '{ print $1 }')"
  for backport_commit in "${backport_commits[@]}"; do
    patch_id="$(git show --format= "$backport_commit" | git patch-id --stable | awk '{ print $1 }')"
    [[ -n "$patch_id" ]] && grep -qxF "$patch_id" <<<"$main_patch_ids" ||
      die "backport commit $backport_commit does not match any commit on origin/main since $base_commit"
  done
elif [[ "$absence_policy" == "--allow-absent" ]]; then
  [[ "$main_commit" == "$expected_commit" ]] ||
    die "candidate release commit is not the fresh origin/main tip"
else
  git merge-base --is-ancestor "$expected_commit" refs/remotes/origin/main ||
    die "tagged release commit is not reachable from fresh origin/main"
fi

if [[ -n "$source_commit" ]]; then
  printf '[verify-release-source] ok: %s at backport %s (%s commits from main onto %s)\n' "$tag" "$expected_commit" "$backported" "$base_commit"
else
  printf '[verify-release-source] ok: %s at reviewed origin/main %s\n' "$tag" "$expected_commit"
fi
