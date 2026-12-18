#!/usr/bin/env bash
set -euo pipefail

# ==========================================================
# 管理员分发前请先修改以下两项内网地址和口令（也可通过命令行参数传入）
# ==========================================================
DEFAULT_SERVER_URL="http://codecount.internal:9090"
DEFAULT_API_TOKEN="REPLACE_WITH_YOUR_API_TOKEN"

SERVER_URL="${1:-${QODER_CODECOUNT_SERVER:-$DEFAULT_SERVER_URL}}"
API_TOKEN="${2:-${QODER_CODECOUNT_TOKEN:-$DEFAULT_API_TOKEN}}"
EMPLOYEE_ID="${3:-${QODER_EMPLOYEE_ID:-}}"

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) BIN_SRC="$SCRIPT_DIR/client/qoder-codecount-linux-amd64" ;;
  aarch64|arm64) BIN_SRC="$SCRIPT_DIR/client/qoder-codecount-linux-arm64" ;;
  *)
    echo "[ERROR] 不支持的 CPU 架构: $ARCH"
    exit 1
    ;;
esac

if [ ! -f "$BIN_SRC" ]; then
  echo "[ERROR] 找不到客户端二进制: $BIN_SRC"
  exit 1
fi

# 优先安装到 /usr/local/bin；若无 root 权限则自动安装到 ~/.local/bin
if [ -w "/usr/local/bin" ]; then
  INSTALL_DIR="/usr/local/bin"
  cp "$BIN_SRC" "$INSTALL_DIR/qoder-codecount"
  chmod +x "$INSTALL_DIR/qoder-codecount"
elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
  INSTALL_DIR="/usr/local/bin"
  sudo cp "$BIN_SRC" "$INSTALL_DIR/qoder-codecount"
  sudo chmod +x "$INSTALL_DIR/qoder-codecount"
else
  INSTALL_DIR="$HOME/.local/bin"
  mkdir -p "$INSTALL_DIR"
  cp "$BIN_SRC" "$INSTALL_DIR/qoder-codecount"
  chmod +x "$INSTALL_DIR/qoder-codecount"
  if [[ ":$PATH:" != *":$INSTALL_DIR:"* ]]; then
    echo "export PATH=\"$INSTALL_DIR:\$PATH\"" >> "$HOME/.bashrc"
    [ -f "$HOME/.zshrc" ] && echo "export PATH=\"$INSTALL_DIR:\$PATH\"" >> "$HOME/.zshrc"
    export PATH="$INSTALL_DIR:$PATH"
  fi
fi

VSIX_SRC="$SCRIPT_DIR/ide-extension/qoder-codecount-ide.vsix"
ARGS=(install --server "$SERVER_URL")
[ -n "$API_TOKEN" ] && ARGS+=(--token "$API_TOKEN")
[ -n "$EMPLOYEE_ID" ] && ARGS+=(--employee-id "$EMPLOYEE_ID")
[ -f "$VSIX_SRC" ] && ARGS+=(--vsix "$VSIX_SRC")

"$INSTALL_DIR/qoder-codecount" "${ARGS[@]}"
echo ""
"$INSTALL_DIR/qoder-codecount" doctor || true
echo ""
echo "=========================================================="
echo "安装完成！重要提示："
echo "1. 如果 Qoder IDE / Remote SSH 当前已打开，请【重启一次 Qoder IDE 或重连 SSH】以加载新的 Hooks 配置！"
echo "2. 随时可执行 '$INSTALL_DIR/qoder-codecount doctor' 自检钩子触发记录。"
echo "=========================================================="
