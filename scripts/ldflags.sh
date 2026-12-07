#!/bin/sh
# 构建版本 stamp：**只此一处**（发布产物与开发构建必须同源）。
#
# 为什么抽出来（2026-12-06）：`mnemo version` 的三段（version / commit / builtAt）以前只在
# scripts/package.sh 里拼，于是仓库里的 dev 构建永远是 `0.0.1-dev` + `commit none`——
# doctor 分不清"这是开发构建"与"装错了版本"，而真机跑的又偏偏是安装位那份旧二进制。
#
# 用法：scripts/ldflags.sh <version>  → 打印 -ldflags 参数串（不换行）
set -eu
cd "$(dirname "$0")/.."
ver="${1:-$(git describe --tags --always --dirty 2>/dev/null || echo 0.0.1-dev)}"
commit="$(git rev-parse --short HEAD 2>/dev/null || echo none)"
stamp="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
printf '%s' "-s -w -X main.version=${ver} -X main.commit=${commit} -X main.builtAt=${stamp}"
