#!/usr/bin/env bash
# Deterministically builds, packs, and dual-verifies the official zteplus-runtime .rpkg.
set -euo pipefail
umask 077

export GOTOOLCHAIN=local GOTELEMETRY=off

PLUGIN_DIR="$(cd "$(dirname "$0")" && pwd)"
if [[ -n "${ZTEPLUS_ROOT:-}" ]]; then
  REPO_ROOT="${ZTEPLUS_ROOT}"
elif [[ -d "${PLUGIN_DIR}/../../../zteplus/src/zteplus" ]]; then
  REPO_ROOT="$(cd "${PLUGIN_DIR}/../../../zteplus" && pwd)"
else
  REPO_ROOT="$(cd "${PLUGIN_DIR}/../../zteplus" && pwd)"
fi
VERIFY_PY="${REPO_ROOT}/tools/verify_rpkg.py"
SIGN_KEY="${RPKG_SIGN_KEY:-${RPKG_KEY:-}}"
PUB_KEY="${RPKG_PUB_KEY:-${RPKG_PUB:-}}"
PYTHON="$(command -v python3)"
VERSION="$("${PYTHON}" -I -c 'import json,sys; print(json.load(open(sys.argv[1], encoding="utf-8"))["version"])' "${PLUGIN_DIR}/manifest.json")"

OUT_PKG="${1:-${PLUGIN_DIR}/zteplus-runtime-${VERSION}-arm64.rpkg}"
command -v xz >/dev/null 2>&1 || { echo "pack.sh: xz is required" >&2; exit 1; }

SCRATCH="$(mktemp -d)"
trap 'rm -rf -- "${SCRATCH}"' EXIT

echo "[1/4] Building rpkg CLI..."
(
  cd "${REPO_ROOT}/src/zteplus"
  GOPROXY=off GOSUMDB=off go build -trimpath -buildvcs=false -o "${SCRATCH}/rpkg" ./cmd/rpkg
)

echo "[2/4] Building linux/arm64 zteplus-runtime and compressing with xz..."
(
  cd "${PLUGIN_DIR}"
  GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build \
    -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
    -o "${SCRATCH}/zteplus-runtime" ./cmd/zteplus-runtime
)
xz -T1 -9e --lzma2=dict=2MiB --check=crc32 -c "${SCRATCH}/zteplus-runtime" > "${SCRATCH}/zteplus-runtime.xz"

echo "[3/4] Packing deterministic runtime .rpkg archive..."
mkdir -p "$(dirname "${OUT_PKG}")"
PACK_ARGS=(
  pack
  -manifest "${PLUGIN_DIR}/manifest.json"
  -format tar
  -asset "bin/zteplus-runtime.xz=${SCRATCH}/zteplus-runtime.xz"
  -asset "README.md=${PLUGIN_DIR}/README.md"
  -asset "LICENSE=${PLUGIN_DIR}/LICENSE"
  -asset "THIRD_PARTY_LICENSES.txt=${PLUGIN_DIR}/THIRD_PARTY_LICENSES.txt"
  -out "${OUT_PKG}"
)
if [[ -n "${SIGN_KEY}" ]]; then
  PACK_ARGS+=(-key "${SIGN_KEY}")
fi
"${SCRATCH}/rpkg" "${PACK_ARGS[@]}" > "${SCRATCH}/packed.json"

echo "[4/4] Dual-verifying with Go rpkg and Python verify_rpkg.py..."
GO_VERIFY=(verify -in "${OUT_PKG}")
PY_VERIFY=("${VERIFY_PY}" --in "${OUT_PKG}")
if [[ -n "${PUB_KEY}" ]]; then
  GO_VERIFY+=(-pub "${PUB_KEY}")
  PY_VERIFY+=(--pub "${PUB_KEY}")
fi
"${SCRATCH}/rpkg" "${GO_VERIFY[@]}" > "${SCRATCH}/go-verified.json"
cmp "${SCRATCH}/packed.json" "${SCRATCH}/go-verified.json"
env -i HOME="${SCRATCH}" PATH='' "${PYTHON}" -I -B -S "${PY_VERIFY[@]}" > "${SCRATCH}/py-verified.json"

PKG_BYTES="$(wc -c < "${OUT_PKG}" | tr -d ' ')"
RAW_BYTES="$(wc -c < "${SCRATCH}/zteplus-runtime" | tr -d ' ')"
XZ_BYTES="$(wc -c < "${SCRATCH}/zteplus-runtime.xz" | tr -d ' ')"
echo "Packed [runtime] ${OUT_PKG} (${PKG_BYTES} B; raw=${RAW_BYTES} B, xz=${XZ_BYTES} B) — Go & Python verified."
shasum -a 256 "${OUT_PKG}"
