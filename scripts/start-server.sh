#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# Read literal values without evaluating shell code. Explicit environment wins.
if [[ -f "$SCRIPT_DIR/server.env" ]]; then
  while IFS='=' read -r name value || [[ -n "$name" ]]; do
    case "$name" in
      CODECOUNT_LISTEN|CODECOUNT_API_TOKEN|CODECOUNT_GITLAB_SECRET)
        if [[ -z "${!name:-}" ]]; then
          export "$name=${value%$'\r'}"
        fi
        ;;
    esac
  done < "$SCRIPT_DIR/server.env"
fi
export CODECOUNT_LISTEN="${CODECOUNT_LISTEN:-:9090}"
export CODECOUNT_DB="${CODECOUNT_DB:-./data/codecount-server.db}"

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) SRV_BIN="$SCRIPT_DIR/server/qoder-codecount-server-linux-amd64" ;;
  aarch64|arm64) SRV_BIN="$SCRIPT_DIR/server/qoder-codecount-server-linux-arm64" ;;
  *)
    echo "[ERROR] 不支持的架构: $ARCH"
    exit 1
    ;;
esac

if [[ ! -x "$SRV_BIN" ]]; then chmod +x "$SRV_BIN"; fi
mkdir -p "$(dirname "$CODECOUNT_DB")"
exec "$SRV_BIN"
