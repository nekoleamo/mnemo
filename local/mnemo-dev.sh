#!/bin/sh
# 开发构建 → 装到安装位 → 重接入口 → 体检（一条命令把"我改的代码"变成"真机在跑的代码"）。
#
# 为什么要有它（2026-12-06 实测）：仓库里的构建是 `0.0.1-dev` + `commit none`，
# 而安装位 `~/.local/bin/mnemo` 停在 v0.4.4（落后 36 个提交）—— 三个入口跑三个不同二进制，
# 于是所有测量都在 dev 构建上跑，真机却在跑旧版。dev 构建未必都是 release，但**它至少有
# 版本 stamp**（git describe），doctor 因此能说清"哪一份在跑"。
#
# 用法：
#   bash local/mnemo-dev.sh                 # 编 + 装 + setup + doctor
#   bash local/mnemo-dev.sh --dry           # 只看会做什么（透传给 setup / doctor）
#   MNEMO_PREFIX=/tmp/bin bash local/mnemo-dev.sh   # 装到别处（默认 ~/.local/bin）
set -eu
cd "$(dirname "$0")/.."

prefix="${MNEMO_PREFIX:-$HOME/.local/bin}"
mkdir -p "$prefix"
ver="$(git describe --tags --always --dirty 2>/dev/null || echo 0.0.1-dev)"

echo "→ 构建 ${ver}（stamp 来自 scripts/ldflags.sh）"
# 与发布产物同一套编译参数：-trimpath 不留本机路径，nofips 守住 20 MB 上限
CGO_ENABLED=0 go build -trimpath -tags nofips \
	-ldflags "$(sh scripts/ldflags.sh "$ver")" -o "$prefix/mnemo" ./cmd/mnemo

on_path="$(command -v mnemo || true)"
if [ -n "$on_path" ] && [ "$on_path" != "$prefix/mnemo" ]; then
	echo "⚠ PATH 里的 mnemo 是 $on_path（不是刚装的 $prefix/mnemo）" >&2
	echo "  setup 按「PATH → ~/.local/bin → 本进程」解析安装位，钩子与 MCP 会写 $on_path。" >&2
	echo "  要么把它换成同一份，要么把这个目录放到 PATH 前面。" >&2
fi

# setup 幂等：重写钩子与 MCP 的 command 到安装位；doctor 逐项体检
"$prefix/mnemo" setup "$@"
if [ $# -eq 0 ]; then
	"$prefix/mnemo" doctor
fi
