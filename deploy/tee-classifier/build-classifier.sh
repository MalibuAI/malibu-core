#!/usr/bin/env bash
# build-classifier.sh — build, smoke-test and (on main) push the TEE classifier image.
#
#   deploy/tee-classifier/build-classifier.sh build [--target runtime-base]
#       Builds HEAD's committed deploy/tee-classifier (raw git blobs, never the
#       working tree). The default target, runtime, bakes in the weights and
#       needs HF_TOKEN_FILE: a file holding a Hugging Face token approved for
#       meta-llama/Llama-Guard-3-1B, handed to BuildKit as a secret mount only
#       (no layer, argument or cache key). runtime-base has no weights and
#       needs no token. For runtime it also builds runtime-base and requires
#       runtime's layers to start with runtime-base's and its image config
#       (entrypoint, user, env...) to equal runtime-base's, and the two added
#       layers to hold only the licence files and the model, so the image is
#       runtime-base plus two layers (licence files, model) whose digests are
#       recorded.
#       DETERMINISM=1: rebuild with --no-cache; the digests must match.
#   deploy/tee-classifier/build-classifier.sh smoke
#       After `build` with the same OUT_DIR: loads the image into Docker (the
#       exporter digest of the loaded image must equal the built one) and
#       runs the built tree's smoke.py; on success it records the digest for push. For
#       runtime-base it also builds and runs the backend-check and convert-env
#       stages.
#   IMAGE_OWNER=MalibuAI deploy/tee-classifier/build-classifier.sh push
#       After `build` and a passing `smoke` of runtime with the same OUT_DIR
#       and `docker login`: re-checks that a cache-hit build still gives the same
#       digest, pushes by digest, tags inputs-<tree id> and prints the pin.
#       Called only by .github/workflows/tee-classifier-image.yml.
#
# The tree id is `git rev-parse HEAD:deploy/tee-classifier`: the build context
# is exactly that tree, so equal tree ids mean equal inputs.
#
# Needs Docker with buildx, python3, git.
set -euo pipefail
cd "$(dirname "$0")/../.."
export GIT_NO_REPLACE_OBJECTS=1 PYTHONDONTWRITEBYTECODE=1

usage() { echo "usage: $0 build [--target runtime|runtime-base] | smoke | push" >&2; exit 2; }
PHASE="${1:-}"; [ $# -gt 0 ] && shift
TARGET=runtime
case "$PHASE" in
  build)
    if [ $# -eq 2 ] && [ "$1" = --target ]; then TARGET="$2"; elif [ $# -ne 0 ]; then usage; fi
    case "$TARGET" in runtime|runtime-base) ;; *) usage ;; esac
    ;;
  smoke|push) [ $# -eq 0 ] || usage ;;
  *) usage ;;
esac

OUT="${OUT_DIR:-$(mktemp -d)}"
mkdir -p "$OUT"
DIR=deploy/tee-classifier
PLATFORM=linux/amd64
SOURCE_DATE_EPOCH=315532800
SUMMARY="${GITHUB_STEP_SUMMARY:-/dev/stdout}"
CTX="$OUT/context"
STATE="$OUT/classifier.state"

digest_of() {
  python3 -c 'import json,re,sys; d=json.load(open(sys.argv[1]))["containerimage.digest"]; assert re.fullmatch(r"sha256:[0-9a-f]{64}", d), d; print(d)' "$1"
}
# For the single manifest in an OCI layout tarball, writes <prefix>.layers
# (manifest digest, then one layer digest per line) and <prefix>.config (the
# image config minus rootfs and history: entrypoint, user, env and the rest).
oci_inspect() { # <tarball> <prefix>
  python3 - "$1" "$2" <<'PY'
import json, sys, tarfile
t = tarfile.open(sys.argv[1])
blob = lambda d: json.load(t.extractfile("blobs/sha256/" + d.split(":", 1)[1]))
idx = json.load(t.extractfile("index.json"))
assert len(idx["manifests"]) == 1, idx
m = blob(idx["manifests"][0]["digest"])
cfg = blob(m["config"]["digest"])
assert len(cfg["rootfs"]["diff_ids"]) == len(m["layers"]), "diff_ids and layers differ"
with open(sys.argv[2] + ".layers", "w") as f:
    f.write("\n".join([idx["manifests"][0]["digest"]] + [l["digest"] for l in m["layers"]]) + "\n")
rest = {k: v for k, v in cfg.items() if k not in ("rootfs", "history")}
with open(sys.argv[2] + ".config", "w") as f:
    json.dump(rest, f, sort_keys=True, indent=1)
PY
}

SECRET=()
secret_for() { # <target>
  SECRET=()
  if [ "$1" = runtime ]; then
    : "${HF_TOKEN_FILE:?HF_TOKEN_FILE (a Hugging Face token approved for meta-llama/Llama-Guard-3-1B) is required for the runtime target}"
    [ -s "$HF_TOKEN_FILE" ] || { echo "HF_TOKEN_FILE is empty or missing" >&2; exit 1; }
    SECRET=(--secret "id=hf_token,src=$HF_TOKEN_FILE")
  fi
}
bx() { # <target> <metadata> <extra args...>
  local target="$1" meta="$2"; shift 2
  secret_for "$target"
  rm -f "$meta"
  docker buildx build --builder "$BUILDER" --platform "$PLATFORM" --provenance=false --sbom=false \
    --build-arg "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH" --target "$target" ${SECRET[@]+"${SECRET[@]}"} \
    -f "$CTX/$DIR/Dockerfile" --metadata-file "$meta" "$@" "$CTX"
}

if [ "$PHASE" = build ]; then
  if [ -n "$(git status --porcelain --ignored -- "$DIR")" ]; then
    echo "refusing: uncommitted or ignored files under $DIR (only committed files are built)" >&2
    git status --short --ignored -- "$DIR" >&2
    exit 1
  fi
  rm -f "$OUT/classifier.smoked"
  SOURCE="$(git rev-parse HEAD)"
  TREE="$(git rev-parse "HEAD:$DIR")"
  rm -rf "$CTX" && mkdir -p "$CTX"
  # Raw blob bytes (no gitattributes, eol or filter conversion), regular files only.
  python3 - "$SOURCE" "$DIR" "$CTX" <<'PY'
import hashlib, os, subprocess, sys
rev, d, ctx = sys.argv[1:]
out = subprocess.run(["git", "ls-tree", "-r", "-z", "--full-tree", rev, "--", d], check=True, capture_output=True).stdout
for entry in filter(None, out.split(b"\0")):
    meta, path = entry.split(b"\t", 1)
    mode, kind, oid = meta.decode().split()
    if kind != "blob" or mode not in ("100644", "100755"):
        sys.exit(f"refusing {path.decode()}: mode {mode} {kind} (regular files only)")
    data = subprocess.run(["git", "cat-file", "blob", oid], check=True, capture_output=True).stdout
    if hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest() != oid:
        sys.exit(f"{path.decode()}: blob does not hash to {oid}")
    dest = os.path.join(ctx, path.decode())
    os.makedirs(os.path.dirname(dest), exist_ok=True)
    with open(dest, "wb") as f:
        f.write(data)
    os.chmod(dest, 0o755 if mode == "100755" else 0o644)
PY
  BUILDKIT_IMAGE="$(grep -v '^#' "$CTX/$DIR/buildkit-image.txt" | head -n1)"
  [[ "$BUILDKIT_IMAGE" =~ ^moby/buildkit:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$ ]] || { echo "bad BuildKit pin: $BUILDKIT_IMAGE" >&2; exit 1; }
  BUILDER="malibu-classifier-${BUILDKIT_IMAGE##*@sha256:}"
  BUILDER="${BUILDER:0:35}"
  docker buildx rm "$BUILDER" >/dev/null 2>&1 || true
  docker buildx create --name "$BUILDER" --driver docker-container --driver-opt "image=$BUILDKIT_IMAGE" >/dev/null

  bx "$TARGET" "$OUT/classifier.metadata.json" \
    --output "type=image,name=malibu-core-tee-classifier:build,push=false,rewrite-timestamp=true"
  DIGEST="$(digest_of "$OUT/classifier.metadata.json")"
  if [ "${DETERMINISM:-0}" = 1 ]; then
    bx "$TARGET" "$OUT/classifier.rebuild.metadata.json" --no-cache \
      --output "type=image,name=malibu-core-tee-classifier:rebuild,push=false,rewrite-timestamp=true"
    AGAIN="$(digest_of "$OUT/classifier.rebuild.metadata.json")"
    if [ "$AGAIN" != "$DIGEST" ]; then
      echo "non-deterministic classifier image ($TARGET): $DIGEST vs --no-cache rebuild $AGAIN" >&2
      exit 1
    fi
  fi
  # Layer map (cache hits): runtime = runtime-base + licence layer + model layer,
  # with the same image config, adding only the licence files and the model.
  bx runtime-base "$OUT/base.oci.metadata.json" --output "type=oci,dest=$OUT/base.oci.tar,rewrite-timestamp=true"
  BASE_DIGEST="$(digest_of "$OUT/base.oci.metadata.json")"
  oci_inspect "$OUT/base.oci.tar" "$OUT/base"
  [ "$(head -n1 "$OUT/base.layers")" = "$BASE_DIGEST" ] || { echo "runtime-base OCI export digest mismatch" >&2; exit 1; }
  EXTRA=""
  if [ "$TARGET" = runtime ]; then
    bx runtime "$OUT/runtime.oci.metadata.json" --output "type=oci,dest=$OUT/runtime.oci.tar,rewrite-timestamp=true"
    [ "$(digest_of "$OUT/runtime.oci.metadata.json")" = "$DIGEST" ] || { echo "runtime OCI export digest differs from the build" >&2; exit 1; }
    oci_inspect "$OUT/runtime.oci.tar" "$OUT/runtime"
    [ "$(head -n1 "$OUT/runtime.layers")" = "$DIGEST" ] || { echo "runtime OCI manifest digest mismatch" >&2; exit 1; }
    nbase=$(($(wc -l <"$OUT/base.layers") - 1))
    nrun=$(($(wc -l <"$OUT/runtime.layers") - 1))
    if [ "$nrun" -ne $((nbase + 2)) ] || ! cmp -s <(tail -n +2 "$OUT/base.layers") <(sed -n "2,$((nbase + 1))p" "$OUT/runtime.layers"); then
      echo "runtime is not runtime-base plus exactly two layers" >&2
      exit 1
    fi
    python3 -I "$CTX/$DIR/check_layers.py" "$OUT/runtime.oci.tar" "$nbase" >"$OUT/runtime.added" ||
      { echo "runtime's added layers hold more than the licence files and the model" >&2; exit 1; }
    cmp -s "$OUT/base.config" "$OUT/runtime.config" || { echo "runtime's image config (entrypoint, user, env...) differs from runtime-base's" >&2; exit 1; }
    EXTRA="$(tail -n 2 "$OUT/runtime.layers" | paste -sd' ' -)"
    rm -f "$OUT/runtime.oci.tar"
  fi
  rm -f "$OUT/base.oci.tar"
  printf '%s\n%s\n%s\n%s\n%s\n%s\n' "$SOURCE" "$TREE" "$TARGET" "$DIGEST" "$BUILDER" "$BASE_DIGEST" >"$STATE"
  {
    echo "### TEE classifier image ($TARGET, built from $SOURCE, not pushed)"
    echo "- tree id (\`git rev-parse HEAD:$DIR\`): \`$TREE\`"
    echo "- digest: \`$DIGEST\`"
    echo "- runtime-base digest (rebuildable without a token): \`$BASE_DIGEST\`"
    if [ -n "$EXTRA" ]; then
      echo "- runtime = runtime-base layers + licence layer + model layer, same image config: \`$EXTRA\`"
      echo "- added layers (check_layers.py; mode uid gid size path):"
      sed 's/^/  - `/; s/$/`/' "$OUT/runtime.added"
      echo "- model file sha256: \`$(cut -d' ' -f1 "$CTX/$DIR/gguf.sha256")\` (gguf.sha256, checked in the build)"
    fi
    echo "- BuildKit: \`$BUILDKIT_IMAGE\`"
    if [ "${DETERMINISM:-0}" = 1 ]; then echo "- determinism: --no-cache rebuild produced the same digest"; fi
  } >>"$SUMMARY"
  exit 0
fi

[ -s "$STATE" ] && [ -d "$CTX/$DIR" ] || { echo "$PHASE: run build first with the same OUT_DIR" >&2; exit 1; }
{ read -r SOURCE && read -r TREE && read -r TARGET && read -r DIGEST && read -r BUILDER && read -r BASE_DIGEST; } <"$STATE"
[ "$SOURCE" = "$(git rev-parse HEAD)" ] || { echo "$PHASE: the build state is for $SOURCE, not HEAD" >&2; exit 1; }

if [ "$PHASE" = smoke ]; then
  bx "$TARGET" "$OUT/classifier.load.metadata.json" \
    --output "type=docker,name=malibu-core-tee-classifier:smoke,rewrite-timestamp=true"
  LOADED="$(digest_of "$OUT/classifier.load.metadata.json")"
  [ "$LOADED" = "$DIGEST" ] || { echo "smoke: loaded image $LOADED is not the built $DIGEST" >&2; exit 1; }
  if [ "$TARGET" = runtime-base ]; then
    bx backend-check "$OUT/check.load.metadata.json" \
      --output "type=docker,name=malibu-core-tee-classifier:backend-check,rewrite-timestamp=true"
    bx convert-env "$OUT/convert.load.metadata.json" \
      --output "type=docker,name=malibu-core-tee-classifier:convert-env,rewrite-timestamp=true"
    python3 "$CTX/$DIR/smoke.py" --image malibu-core-tee-classifier:smoke --base-only \
      --backend-check-image malibu-core-tee-classifier:backend-check \
      --convert-env-image malibu-core-tee-classifier:convert-env
  else
    python3 "$CTX/$DIR/smoke.py" --image malibu-core-tee-classifier:smoke
  fi
  printf '%s %s\n' "$SOURCE" "$DIGEST" >"$OUT/classifier.smoked"
  exit 0
fi

# push
[ "$TARGET" = runtime ] || { echo "push: only the runtime target is published" >&2; exit 1; }
[ "$(cat "$OUT/classifier.smoked" 2>/dev/null)" = "$SOURCE $DIGEST" ] || { echo "push: smoke has not passed for $DIGEST" >&2; exit 1; }
OWNER="$(printf '%s' "${IMAGE_OWNER:?IMAGE_OWNER is required}" | tr '[:upper:]' '[:lower:]')"
[ "$OWNER" = malibuai ] || { echo "push: IMAGE_OWNER must be MalibuAI, got $IMAGE_OWNER" >&2; exit 1; }
IMAGETOOLS_HELP="$(docker buildx imagetools create --help 2>&1 || true)"
[[ "$IMAGETOOLS_HELP" == *--prefer-index* ]] || { echo "push: buildx has no imagetools create --prefer-index" >&2; exit 1; }
REPO="ghcr.io/$OWNER/malibu-core-tee-classifier"
# Nothing is uploaded unless a cache-hit build still yields the smoke-tested digest.
bx runtime "$OUT/classifier.prepush.metadata.json" \
  --output "type=image,name=malibu-core-tee-classifier:prepush,push=false,rewrite-timestamp=true"
[ "$(digest_of "$OUT/classifier.prepush.metadata.json")" = "$DIGEST" ] || { echo "push: the build no longer yields $DIGEST; refusing to upload" >&2; exit 1; }
bx runtime "$OUT/classifier.push.metadata.json" \
  --output "type=image,name=$REPO,push-by-digest=true,name-canonical=true,push=true,rewrite-timestamp=true"
PUSHED="$(digest_of "$OUT/classifier.push.metadata.json")"
[ "$PUSHED" = "$DIGEST" ] || { echo "pushed digest $PUSHED differs from the built and smoke-tested $DIGEST" >&2; exit 1; }

# Tag (convenience and retention only; deployments pin the digest). Never moved.
tag="$REPO:inputs-$TREE"
tag_digest() {
  docker buildx imagetools inspect --format '{{json .Manifest}}' "$1" |
    python3 -c 'import json,re,sys; d=json.load(sys.stdin)["digest"]; assert re.fullmatch(r"sha256:[0-9a-f]{64}", d), d; print(d)'
}
if docker buildx imagetools inspect "$tag" >/dev/null 2>"$OUT/inspect.err"; then
  existing="$(tag_digest "$tag")"
  [ "$existing" = "$DIGEST" ] || { echo "refusing to move $tag from $existing to $DIGEST (non-reproducible build?)" >&2; exit 1; }
elif grep -qiE 'not found|manifest unknown' "$OUT/inspect.err"; then
  docker buildx imagetools create --prefer-index=false --tag "$tag" "$REPO@$DIGEST"
  [ "$(tag_digest "$tag")" = "$DIGEST" ] || { echo "$tag does not resolve to $DIGEST" >&2; exit 1; }
else
  cat "$OUT/inspect.err" >&2
  echo "cannot inspect $tag; refusing to tag blindly" >&2
  exit 1
fi
printf '%s@%s\n' "$REPO" "$DIGEST" >"$OUT/classifier.pushed"
{
  echo "### TEE classifier image pushed"
  echo "- image-source-commit: \`$SOURCE\`, tree id: \`$TREE\`"
  echo "- pin: \`$REPO@$DIGEST\` (tag \`inputs-$TREE\`)"
  echo "- runtime-base digest: \`$BASE_DIGEST\`"
} >>"$SUMMARY"
