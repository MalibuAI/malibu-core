#!/usr/bin/env bash
# build-tee-router.sh — the single owner of the enclave tee-router build.
#
# Builds the static linux/amd64 `zdr_ramonly` tee-router, runs the zero-exception
# binary ZDR gate on exactly those bytes, and only then moves the binary into
# place and writes the `malibu.binary-zdr-proof.v1` proof plus the
# `malibu.confinement-manifest.v1` that attaches it. Called by build-linux.sh and
# CI (`tee-router-zdr`).
#
# Outputs (in $OUT_DIR, default gateway/dist):
#   tee-router-linux-amd64
#   tee-router-linux-amd64.binary-zdr-proof.json
#   tee-router-linux-amd64.confinement-manifest.json
set -euo pipefail
cd "$(dirname "$0")/.."
REPO_ROOT="$(git rev-parse --show-toplevel)"

OUT_DIR="${OUT_DIR:-dist}"
RELEASE_VERSION="${RELEASE_VERSION:-$(git describe --always --dirty --tags 2>/dev/null || git rev-parse --short HEAD)}"
GIT_COMMIT="${GIT_COMMIT:-$(git rev-parse HEAD)}"
BUILD_TAGS="zdr_ramonly"

BIN="$OUT_DIR/tee-router-linux-amd64"
PROOF="$BIN.binary-zdr-proof.json"
MANIFEST="$BIN.confinement-manifest.json"

mkdir -p "$OUT_DIR"
STAGE="$(mktemp -d "$OUT_DIR/.tee-router-stage.XXXXXX")"
trap 'rm -rf "$STAGE"' EXIT

CGO_ENABLED=0 GOENV=off GOFLAGS='-mod=readonly' GOWORK=off GOOS=linux GOARCH=amd64 \
  go build -trimpath -buildvcs=false -tags "$BUILD_TAGS" -o "$STAGE/tee-router-linux-amd64" ./cmd/tee-router

# Zero --allow-symbol exceptions: an enclave build that links a banned symbol never leaves staging.
python3 "$REPO_ROOT/scripts/release/verify_binary_zdr.py" \
  --binary "$STAGE/tee-router-linux-amd64" --name tee-router --require-static \
  --out "$STAGE/proof.json"

# Manifest is generated against the staged bytes; all three outputs move into
# place together so dist/ never pairs a new binary with a stale manifest.
python3 "$REPO_ROOT/scripts/release/gen_confinement_manifest.py" \
  --release-version "$RELEASE_VERSION" --git-commit "$GIT_COMMIT" \
  --build-tag "$BUILD_TAGS" \
  --artifact "tee-router=$STAGE/tee-router-linux-amd64" \
  --profile "gateway-tee=$REPO_ROOT/security/confinement/gateway-tee.seccomp.json" \
  --zdr-spec "$REPO_ROOT/golden/specs/zdr-confinement.spec.json" \
  --binary-zdr-proof "$STAGE/proof.json" \
  --out "$STAGE/manifest.json"

rm -f "$BIN" "$PROOF" "$MANIFEST"
mv -f "$STAGE/tee-router-linux-amd64" "$BIN"
mv -f "$STAGE/proof.json" "$PROOF"
mv -f "$STAGE/manifest.json" "$MANIFEST"

echo "built $BIN (zdr_ramonly, zero-exception binary ZDR proof: $PROOF, manifest: $MANIFEST)"
