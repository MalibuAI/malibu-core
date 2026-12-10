#!/usr/bin/env bash
# build-images.sh — build, gate, verify pins and (optionally) push the TEE staging images.
#
# Used by .github/workflows/ci.yml (job tee-images) and
# .github/workflows/tee-images.yml; runnable locally with Docker
# (README "Building, pinning and reproducing the images").
#
#   deploy/tee/build-images.sh build [--source <commit>]   # build + gate (default source: HEAD)
#   deploy/tee/build-images.sh pins --base <rev> [--previous <rev>]   # rebuild the pinned source with ITS tooling, compare
#   IMAGE_OWNER=<ghcr owner> deploy/tee/build-images.sh push   # after `build` of HEAD, same OUT_DIR
#   deploy/tee/build-images.sh check-public [--compose-from <commit>]   # pinned digests pullable WITHOUT credentials
#   DETERMINISM=1 ...                                      # build/pins: + --no-cache rebuild, digests must match
#
# build (fail closed):
#   1. export the input blobs of the source commit (image_inputs.py export:
#      raw `git cat-file` bytes, each re-hashed) into $OUT_DIR/context;
#   2. build both images from that context (not pushed), record the digests;
#   3. export the tee-router final stage of the same build and gate its binary
#      with verify_binary_zdr.py --require-static, zero exceptions;
#   4. (DETERMINISM=1) rebuild with --no-cache, digests must match;
#   5. write the build state and print the pin lines for this source.
# pins: read the pins from HEAD's committed compose file. If pinned, the
#   pinned image-source-commit must be on the first-parent chain of --base
#   (reviewed main code) and its inputs must hash to the pinned
#   image-inputs-id. The source commit is then cloned on its own and ITS OWN
#   deploy/tee/build-images.sh `build` runs there (its Dockerfiles, BuildKit
#   pin, gate script, image_inputs.py); this checkout only orchestrates and
#   compares the digests and proof with the pins. --previous names the rev
#   holding the previous pins: a repin to an ancestor of them is flagged.
#   Later commits on main do not invalidate pins. Requirement: the source's own
#   tooling must still run on today's runners (bash, docker, buildx, Go).
# push (after `docker login`; the source must be HEAD):
#   6. load and check the build state (same source, same image-inputs-id, same
#      proof file);
#   7. rebuild with a push-by-digest output. This is a BuildKit cache hit of the
#      gated build (same builder, same context), not a fresh build; the pushed
#      digest must equal the gated build's digest or the push fails;
#   8. pull the tee-router back BY DIGEST, extract the binary, re-gate it and
#      require byte equality with the gated binary;
#   9. only then tag `inputs-<image-inputs-id>` (convenience only, see below).
#
# Only digests are trusted. The compose file pins digests; the
# `inputs-<id>` tag is a convenience that anyone with package write access can
# move, so nothing here resolves an image by tag for a security decision.
#
# The checker and the pin comparison read HEAD's COMMITTED deployment files;
# a modified deploy/tee, checker or confinement profile in the working tree is
# refused. Uncommitted changes to image inputs are never built.
#
# Reproducibility is content-derived (deploy/tee/image_inputs.py): VERSION is
# the image-inputs-id and SOURCE_DATE_EPOCH the constant 315532800. Commit
# hashes and times never enter the build. linux/amd64,
# rewrite-timestamp=true, no provenance/SBOM attestations, BuildKit pinned in
# deploy/tee/buildkit-image.txt.
#
# Needs bash >= 4.4 (macOS: Homebrew bash), Docker with buildx, python3, git.
if [ -z "${BASH_VERSINFO:-}" ] || [ "${BASH_VERSINFO[0]}" -lt 4 ] || { [ "${BASH_VERSINFO[0]}" -eq 4 ] && [ "${BASH_VERSINFO[1]}" -lt 4 ]; }; then
  echo "build-images.sh needs bash >= 4.4 (macOS: brew install bash)" >&2
  exit 1
fi
set -euo pipefail
shopt -s inherit_errexit
cd "$(dirname "$0")/../.."
export GIT_NO_REPLACE_OBJECTS=1
# No interpreter writes bytecode into the checkout (ignored .pyc files are refused).
export PYTHONDONTWRITEBYTECODE=1

usage() {
  echo "usage: $0 build [--source <commit>] | pins --base <rev> [--previous <rev>] [--compose-from <commit>] | push | check-public [--compose-from <commit>]" >&2
  exit 2
}
PHASE="${1:-}"
[ $# -gt 0 ] && shift
SOURCE_REV=HEAD
COMPOSE_FROM=HEAD
case "$PHASE" in
  build)
    if [ $# -eq 2 ] && [ "$1" = --source ]; then
      SOURCE_REV="$2"
    elif [ $# -ne 0 ]; then
      usage
    fi
    ;;
  pins)
    PINS_BASE="" PINS_PREVIOUS=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --base) [ $# -ge 2 ] || usage; PINS_BASE="$2"; shift 2 ;;
        --previous) [ $# -ge 2 ] || usage; PINS_PREVIOUS="$2"; shift 2 ;;
        --compose-from) [ $# -ge 2 ] || usage; COMPOSE_FROM="$2"; shift 2 ;;
        *) usage ;;
      esac
    done
    [ -n "$PINS_BASE" ] || usage
    ;;
  check-public)
    if [ $# -eq 2 ] && [ "$1" = --compose-from ]; then
      COMPOSE_FROM="$2"
    elif [ $# -ne 0 ]; then
      usage
    fi
    ;;
  push) [ $# -eq 0 ] || usage ;;
  *) usage ;;
esac

DETERMINISM="${DETERMINISM:-0}"
PLATFORM=linux/amd64
# -B: no bytecode written or needed; -P: the script directory is not on sys.path.
II=(python3 -B -P deploy/tee/image_inputs.py)
OUT="${OUT_DIR:-$(mktemp -d)}"
mkdir -p "$OUT"
SUMMARY="${GITHUB_STEP_SUMMARY:-/dev/stdout}"
STATE="$OUT/build-state.json"
CTX="$OUT/context"
COMPOSE_AT_HEAD="$OUT/compose.HEAD.yaml"

# Deployment files must be committed: the checker and the pins come from HEAD.
dirty="$(git status --porcelain -- deploy/tee scripts/check_tee_compose.py security/confinement)"
# Ignored Python files (.pyc, __pycache__, .py) next to the tooling are refused too.
ignored_py="$(git status --porcelain --ignored -- deploy/tee scripts security/confinement | grep -E '^!! .*(\.pyc?|__pycache__/?)$' || true)"
dirty="$dirty$ignored_py"
if [ -n "$dirty" ]; then
  echo "refusing: uncommitted changes to deployment files (commit them first):" >&2
  echo "$dirty" >&2
  exit 1
fi
# assume-unchanged (lowercase tag) and skip-worktree (S) entries hide edits from
# `git status`; refuse them under the deployment paths.
hidden="$(git ls-files -v -- deploy/tee scripts/check_tee_compose.py security/confinement | grep -E '^([a-z]|S) ' || true)"
if [ -n "$hidden" ]; then
  echo "refusing: assume-unchanged / skip-worktree entries under deployment paths (git update-index --no-assume-unchanged --no-skip-worktree):" >&2
  echo "$hidden" >&2
  exit 1
fi
# --compose-from <commit>: read the pins of a deployed commit while running
# this (trusted, origin/main) checkout's tooling; the commit is only read.
# Read through image_inputs.py show: the blob must be a regular file (a symlink is refused).
"${II[@]}" show --rev "$COMPOSE_FROM" --path deploy/tee/docker-compose.staging.yaml >"$COMPOSE_AT_HEAD"

if [ "$PHASE" = check-public ]; then
  # Anonymous (no credentials) pull check of the pinned digests on GHCR.
  exec "${II[@]}" check-public --compose "$COMPOSE_AT_HEAD"
fi

if [ "$PHASE" = pins ]; then
  # Only orchestration and comparison run from this checkout.
  exec "${II[@]}" pins --compose "$COMPOSE_AT_HEAD" --base "$PINS_BASE" --previous "$PINS_PREVIOUS" --out "$OUT/pins"
fi

SOURCE="$("${II[@]}" resolve "$SOURCE_REV")"
INPUTS_ID="$("${II[@]}" id --rev "$SOURCE")"
SOURCE_DATE_EPOCH="$("${II[@]}" source-date-epoch)"
export SOURCE_DATE_EPOCH
INPUT_PATHS="$("${II[@]}" paths)" # a failure stops the script (no process substitution)
mapfile -t IMAGE_INPUTS <<<"$INPUT_PATHS"
if [ "$SOURCE" = "$(git rev-parse HEAD)" ] && [ -n "$(git status --porcelain --ignored -- "${IMAGE_INPUTS[@]}")" ]; then
  echo "note: building the COMMITTED inputs of $SOURCE; these local changes / ignored files are not in the images:" >&2
  git status --short --ignored -- "${IMAGE_INPUTS[@]}" >&2
fi
rm -rf "$CTX"
"${II[@]}" export "$CTX" --rev "$SOURCE" >/dev/null
# BuildKit as pinned by the SOURCE commit (an image input), not the checkout.
BUILDKIT_IMAGE="$("${II[@]}" buildkit --file "$CTX/deploy/tee/buildkit-image.txt")"
BUILDKIT_DIGEST="${BUILDKIT_IMAGE##*@sha256:}"
# The builder name carries the BuildKit digest (see the builder record below).
BUILDER="malibu-tee-${BUILDKIT_DIGEST:0:16}"

sha256() { python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"; }
metadata_digest() {
  python3 -c 'import json,re,sys; d=json.load(open(sys.argv[1]))["containerimage.digest"]; assert re.fullmatch(r"sha256:[0-9a-f]{64}", d), d; print(d)' "$1"
}
gate() { # <binary> <proof-out>
  python3 "$CTX/scripts/release/verify_binary_zdr.py" --binary "$1" --name tee-router --require-static --out "$2"
  python3 - "$2" <<'PY'
import json, sys
p = json.load(open(sys.argv[1]))
assert p["passed"] is True and p["violations"] == [], p["violations"]
assert p["allowed_exceptions"] == [] and p["is_static_elf"] is True
PY
}
build() { # <name> <metadata-file> <extra buildx args...>
  local name="$1" meta="$2"
  shift 2
  rm -f "$meta"
  docker buildx build --builder "$BUILDER" --platform "$PLATFORM" --provenance=false --sbom=false \
    --build-arg "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH" --build-arg "VERSION=$INPUTS_ID" \
    -f "$CTX/deploy/tee/Dockerfile.$name" --metadata-file "$meta" "$@" "$CTX"
}
summary() {
  echo "### TEE staging images ($1)"
  echo "- ref: \`${GITHUB_REF:-local}\`, checkout: \`$(git rev-parse HEAD)\`"
  echo "- image-source-commit: \`$SOURCE\`, image-inputs-id: \`$INPUTS_ID\`, SOURCE_DATE_EPOCH=\`$SOURCE_DATE_EPOCH\`"
  echo "- BuildKit: \`$BUILDKIT_IMAGE\`"
  echo "- gateway: \`$2$GATEWAY_DIGEST\`"
  echo "- tee-router: \`$3$TEE_ROUTER_DIGEST\`"
  echo "- tee-router binary sha256: \`$BIN_SHA\` (binary ZDR gate passed)"
  echo "- TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: \`$PROOF_SHA\` (symbol_extractor: $EXTRACTOR)"
  if [ "$DETERMINISM" = "1" ]; then echo "- determinism: --no-cache rebuild produced identical digests"; fi
  # Pasteable pin lines come only from the publish run on main (after push) or
  # from a local run; a CI build of a PR merge commit can never be pinned.
  if [ -n "${GITHUB_ACTIONS:-}" ] && { [ "$PHASE" != push ] || [ "${GITHUB_REF:-}" != refs/heads/main ]; }; then
    echo "- pin lines: not pinnable (PR merge commit or pre-push build); use the tee-images.yml publish run on main"
    return
  fi
  echo "- pin lines for deploy/tee/docker-compose.staging.yaml:"
  echo '```'
  python3 -c 'import sys; sys.path.insert(0, "deploy/tee"); import image_inputs as m; print(m.pin_block(*sys.argv[1:]), end="")' \
    "$SOURCE" "$INPUTS_ID" "$GATEWAY_DIGEST" "$TEE_ROUTER_DIGEST" "$PROOF_SHA"
  echo '```'
}

# Only a builder this run created from the pinned image is used. The build
# phase always creates it fresh (removing a same-named builder) and records it
# in $OUT_DIR; the push phase, which needs the build phase's cache, reuses it
# only with that record.
BUILDER_RECORD="$OUT/builder"
if [ "$PHASE" = build ]; then
  if docker buildx inspect "$BUILDER" >/dev/null 2>&1; then
    echo "note: removing existing builder $BUILDER; this run creates its own from $BUILDKIT_IMAGE" >&2
    docker buildx rm "$BUILDER" >/dev/null
  fi
  docker buildx create --name "$BUILDER" --driver docker-container --driver-opt "image=$BUILDKIT_IMAGE" >/dev/null
  printf '%s %s\n' "$BUILDER" "$BUILDKIT_IMAGE" >"$BUILDER_RECORD"
elif [ "$(cat "$BUILDER_RECORD" 2>/dev/null)" != "$BUILDER $BUILDKIT_IMAGE" ]; then
  echo "push: builder $BUILDER was not created by the build phase in $OUT; run build first with the same OUT_DIR" >&2
  exit 1
fi

if [ "$PHASE" = build ]; then
  rm -f "$STATE"
  python3 -B -P scripts/check_tee_compose.py

  # 2. Build both images (not pushed).
  for name in gateway tee-router; do
    build "$name" "$OUT/$name.metadata.json" \
      --output "type=image,name=malibu-core-$name:build,push=false,rewrite-timestamp=true"
  done
  GATEWAY_DIGEST="$(metadata_digest "$OUT/gateway.metadata.json")"
  TEE_ROUTER_DIGEST="$(metadata_digest "$OUT/tee-router.metadata.json")"

  # 3. Gate the tee-router binary of that build (cache hit: same bytes).
  rm -rf "$OUT/tee-router-rootfs"
  build tee-router "$OUT/tee-router.rootfs.metadata.json" --output "type=local,dest=$OUT/tee-router-rootfs"
  GATED="$OUT/tee-router-rootfs/usr/local/bin/tee-router"
  gate "$GATED" "$OUT/tee-router.binary-zdr-proof.json"
  BIN_SHA="$(sha256 "$GATED")"
  PROOF_SHA="$(sha256 "$OUT/tee-router.binary-zdr-proof.json")"
  EXTRACTOR="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["symbol_extractor"])' "$OUT/tee-router.binary-zdr-proof.json")"

  # 4. Determinism.
  if [ "$DETERMINISM" = "1" ]; then
    for name in gateway tee-router; do
      build "$name" "$OUT/$name.rebuild.metadata.json" --no-cache \
        --output "type=image,name=malibu-core-$name:rebuild,push=false,rewrite-timestamp=true"
    done
    for pair in "gateway:$GATEWAY_DIGEST" "tee-router:$TEE_ROUTER_DIGEST"; do
      name="${pair%%:*}" first="${pair#*:}"
      again="$(metadata_digest "$OUT/$name.rebuild.metadata.json")"
      if [ "$again" != "$first" ]; then
        echo "non-deterministic $name image: $first vs --no-cache rebuild $again" >&2
        exit 1
      fi
    done
  fi

  summary "$PHASE: built and gated from $SOURCE, not pushed" "" "" >>"$SUMMARY"
  "${II[@]}" state-write --state "$STATE" --source "$SOURCE" --inputs-id "$INPUTS_ID" \
    --gateway "$GATEWAY_DIGEST" --tee-router "$TEE_ROUTER_DIGEST" --bin-sha "$BIN_SHA" \
    --proof "$PROOF_SHA" --extractor "$EXTRACTOR"
  exit 0
fi

# --- push phase ------------------------------------------------------------------
if [ "$SOURCE" != "$(git rev-parse HEAD)" ]; then
  echo "push: only HEAD's images are published" >&2
  exit 1
fi
"${II[@]}" state-load --state "$STATE" --source "$SOURCE" --inputs-id "$INPUTS_ID" \
  --proof-file "$OUT/tee-router.binary-zdr-proof.json" >"$OUT/state.values"
{
  read -r _ && read -r _ && read -r GATEWAY_DIGEST && read -r TEE_ROUTER_DIGEST &&
    read -r BIN_SHA && read -r PROOF_SHA && read -r EXTRACTOR
} <"$OUT/state.values"
: "${IMAGE_OWNER:?IMAGE_OWNER (ghcr namespace) is required for push}"
OWNER="$(printf '%s' "$IMAGE_OWNER" | tr '[:upper:]' '[:lower:]')"
# The compose pins, pin lines and the public check all name ghcr.io/malibuai.
if [ "$OWNER" != malibuai ]; then
  echo "push: IMAGE_OWNER must be MalibuAI (the namespace the compose file pins), got $IMAGE_OWNER" >&2
  exit 1
fi
# Capture first: `cmd | grep -q` can fail under pipefail (SIGPIPE) even on a match.
IMAGETOOLS_HELP="$(docker buildx imagetools create --help 2>&1 || true)"
if [[ "$IMAGETOOLS_HELP" != *--prefer-index* ]]; then
  echo "push: this buildx has no \`imagetools create --prefer-index\`; refusing to tag (it would wrap the manifest in an index)" >&2
  exit 1
fi

# 7. Push by digest only (cache hit of the gated build), then pull back and re-gate.
for name in gateway tee-router; do
  repo="ghcr.io/$OWNER/malibu-core-$name"
  build "$name" "$OUT/$name.push.metadata.json" \
    --output "type=image,name=$repo,push-by-digest=true,name-canonical=true,push=true,rewrite-timestamp=true"
  pushed="$(metadata_digest "$OUT/$name.push.metadata.json")"
  if [ "$name" = gateway ]; then want="$GATEWAY_DIGEST"; else want="$TEE_ROUTER_DIGEST"; fi
  if [ "$pushed" != "$want" ]; then
    echo "pushed $name digest $pushed differs from the gated build $want" >&2
    exit 1
  fi
done

ref="ghcr.io/$OWNER/malibu-core-tee-router@$TEE_ROUTER_DIGEST"
docker pull --platform "$PLATFORM" "$ref" >/dev/null
cid="$(docker create --platform "$PLATFORM" "$ref")"
trap 'docker rm -f "$cid" >/dev/null 2>&1 || true' EXIT
docker cp "$cid:/usr/local/bin/tee-router" "$OUT/tee-router.pushed"
gate "$OUT/tee-router.pushed" "$OUT/tee-router.pushed.proof.json"
if [ "$(sha256 "$OUT/tee-router.pushed")" != "$BIN_SHA" ]; then
  echo "pushed tee-router binary differs from the gated binary $BIN_SHA" >&2
  exit 1
fi
cmp "$OUT/tee-router.binary-zdr-proof.json" "$OUT/tee-router.pushed.proof.json"

# 9. Gates passed: add the human-readable tag. Convenience only: tags are not
# protected (any package writer can move them); deployments pin digests.
# --prefer-index=false makes the tag point at the pushed manifest itself.
tag_digest() { # <ref>: digest of the manifest the ref resolves to
  docker buildx imagetools inspect --format '{{json .Manifest}}' "$1" |
    python3 -c 'import json,re,sys; d=json.load(sys.stdin)["digest"]; assert re.fullmatch(r"sha256:[0-9a-f]{64}", d), d; print(d)'
}
for pair in "gateway:$GATEWAY_DIGEST" "tee-router:$TEE_ROUTER_DIGEST"; do
  name="${pair%%:*}" digest="${pair#*:}"
  repo="ghcr.io/$OWNER/malibu-core-$name"
  tag="$repo:inputs-$INPUTS_ID"
  if docker buildx imagetools inspect "$tag" >/dev/null 2>"$OUT/inspect.err"; then
    existing="$(tag_digest "$tag")"
    if [ "$existing" != "$digest" ]; then
      echo "refusing to move $tag: it points at $existing, this build is $digest." >&2
      echo "Tags are never moved; investigate the non-reproducible build before pinning either digest." >&2
      exit 1
    fi
    echo "$tag already points at $digest"
  elif grep -qiE 'not found|manifest unknown' "$OUT/inspect.err"; then
    docker buildx imagetools create --prefer-index=false --tag "$tag" "$repo@$digest"
    tagged="$(tag_digest "$tag")"
    if [ "$tagged" != "$digest" ]; then
      echo "$tag resolves to $tagged, expected the pushed manifest $digest" >&2
      exit 1
    fi
  else
    cat "$OUT/inspect.err" >&2
    echo "cannot inspect $tag; refusing to tag blindly" >&2
    exit 1
  fi
done

summary "pushed" "ghcr.io/$OWNER/malibu-core-gateway@" "ghcr.io/$OWNER/malibu-core-tee-router@" >>"$SUMMARY"
