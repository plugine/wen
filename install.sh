#!/usr/bin/env bash
# wen 安装脚本：从源码构建并安装到 PATH，然后引导初始化。
# 用法：
#   ./install.sh              # 构建 + 安装到 ~/.local/bin + 运行 wen init
#   PREFIX=/usr/local ./install.sh   # 自定义安装目录
#   ./install.sh --no-init    # 只构建安装，不跑 init
set -euo pipefail

PREFIX="${PREFIX:-$HOME/.local/bin}"
RUN_INIT=1
for arg in "$@"; do
  case "$arg" in
    --no-init) RUN_INIT=0 ;;
    -h|--help) sed -n '2,8p' "$0"; exit 0 ;;
    *) echo "未知参数: $arg" >&2; exit 2 ;;
  esac
done

# 定位脚本所在目录（支持从任意 cwd 调用）
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SRC_DIR"

# 1. 检查 go
if ! command -v go >/dev/null 2>&1; then
  echo "✗ 未找到 go，请先安装 Go 1.26+：https://go.dev/dl/" >&2
  exit 1
fi
echo "· Go: $(go version)"

# 2. 构建
echo "· 构建 wen ..."
go build -trimpath -ldflags "-s -w" -o wen ./cmd/wen
echo "✓ 构建完成: $SRC_DIR/wen"

# 3. 安装
mkdir -p "$PREFIX"
install -m 755 wen "$PREFIX/wen"
echo "✓ 已安装到 $PREFIX/wen"

# 4. PATH 检查
case ":$PATH:" in
  *":$PREFIX:"*) ;;
  *)
    echo "⚠ $PREFIX 不在 PATH 中，请把下面一行加入 shell rc："
    echo "    export PATH=\"$PREFIX:\$PATH\""
    ;;
esac

# 5. 初始化（凭据 + shell 包装）
if [ "$RUN_INIT" = 1 ]; then
  echo "· 运行 wen init ..."
  "$PREFIX/wen" init || echo "⚠ init 未完成，可稍后手动运行: wen init"
fi

echo
echo "完成。重开终端或 source rc 文件后，直接输入："
echo "    wen 这里有多少个文件"
