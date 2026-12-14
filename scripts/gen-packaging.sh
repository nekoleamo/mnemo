#!/usr/bin/env bash
# 渲染分发清单：Homebrew formula + Scoop manifest，sha256 全部取自真实产物。
#
# 用法：
#   bash scripts/gen-packaging.sh v0.1.0                  # 读 dist/v0.1.0/SHA256SUMS，写到 dist/v0.1.0/packaging/
#   bash scripts/gen-packaging.sh v0.1.0 --dir d          # 指定产物目录
#   bash scripts/gen-packaging.sh v0.1.0 --mirror gitee   # 另出 Gitee 版（url/homepage 换源，sha256 逐字不变）
#
# 为什么要 `--mirror gitee`（2026-12-09）：模板里的 url 是硬编码 GitHub 的。只把同一份清单
# 推到 gitee 的 tap/bucket，用户加了镜像桶照样从 GitHub 下载 —— 镜像等于没做。
# 换源只换**下载地址与 homepage**：sha256 一个字符都不动（两边是同一批字节，哈希通用），
# `brew install` / `scoop install` 才能真正用上国内链路。
#
# 为什么单独一步而不是塞进 package.sh：产物（二进制）与**分发渠道**是两件事 ——
# 产物错了要重打，清单错了只改一行 hash。而且这一步要先有 SHA256SUMS 才能跑。
set -euo pipefail

cd "$(dirname "$0")/.."

ver="${1:?用法: scripts/gen-packaging.sh vX.Y.Z [--dir 产物目录] [--mirror gitee]}"
shift || true
dir="dist/${ver}"
mirror="github"
# Gitee 侧的仓库坐标与 GitHub 不同（账号名不一样），可用 env 覆盖
GH_BASE="https://github.com/nekoleamo/mnemo"
GITEE_REPO="${MNEMO_GITEE_REPO:-null_593_5354/mnemo}"
GITEE_BASE="https://gitee.com/${GITEE_REPO}"
while [ $# -gt 0 ]; do
  case "$1" in
  --dir) dir="${2:?--dir 需要值}"; shift 2 ;;
  --mirror) mirror="${2:?--mirror 需要值（github|gitee）}"; shift 2 ;;
  *) echo "未知参数：$1" >&2; exit 2 ;;
  esac
done
case "$mirror" in github|gitee) ;; *) echo "--mirror 只认 github / gitee（拿到 ${mirror}）" >&2; exit 2 ;; esac

sums="$dir/SHA256SUMS"
[ -f "$sums" ] || { echo "✗ 找不到 ${sums}（先跑 scripts/package.sh ${ver}）" >&2; exit 1; }

# sha256_of <产物名>：从 SHA256SUMS 里取（格式 "<hash>  ./<name>"，两种写法都认）
sha256_of() {
  local name="$1" h
  h="$(awk -v n="$name" '$2 == n || $2 == "./" n { print $1 }' "$sums")"
  [ -n "$h" ] || { echo "✗ SHA256SUMS 里没有 $name" >&2; exit 1; }
  printf '%s\n' "$h"
}

v="${ver#v}" # formula / manifest 里的 version 不带 v
out="$dir/packaging"
[ "$mirror" = gitee ] && out="$dir/packaging-gitee"
mkdir -p "$out"

render() { # render <模板> <输出> 之后用替换表
  local tmpl="$1" dst="$2"
  sed \
    -e "s/@@VERSION@@/${v}/g" \
    -e "s/@@SHA_DARWIN_ARM64@@/$(sha256_of "mnemo_${ver}_darwin_arm64.tar.gz")/g" \
    -e "s/@@SHA_DARWIN_AMD64@@/$(sha256_of "mnemo_${ver}_darwin_amd64.tar.gz")/g" \
    -e "s/@@SHA_LINUX_ARM64@@/$(sha256_of "mnemo_${ver}_linux_arm64.tar.gz")/g" \
    -e "s/@@SHA_LINUX_AMD64@@/$(sha256_of "mnemo_${ver}_linux_amd64.tar.gz")/g" \
    -e "s/@@SHA_WINDOWS_AMD64@@/sha256:$(sha256_of "mnemo_${ver}_windows_amd64.zip")/g" \
    "$tmpl" >"$dst"
}

render packaging/homebrew/mnemo.rb.tmpl "$out/mnemo.rb"
render packaging/scoop/mnemo.json.tmpl "$out/mnemo.json"

if [ "$mirror" = gitee ]; then
  # 换源只动地址：release 下载前缀 + homepage + scoop 的 autoupdate（保持以后也走 Gitee）。
  # 不动的是 version / sha256 / hash / 架构分支 / install 段 —— 这些两边必须逐字相同。
  # 只换"下载地址 / homepage"这几类行：scoop 的 `checkver.github` 必须留在 GitHub ——
  # 版本发现只有一个事实源，把 checkver 也改到 Gitee 会让 autoupdate 失效。
  for f in "$out/mnemo.rb" "$out/mnemo.json"; do
    sed -i.bak \
      -e '/"url":/s|'"${GH_BASE}"'|'"${GITEE_BASE}"'|g' \
      -e '/"homepage":/s|'"${GH_BASE}"'|'"${GITEE_BASE}"'|g' \
      -e '/url "/s|'"${GH_BASE}"'|'"${GITEE_BASE}"'|g' \
      -e '/homepage "/s|'"${GH_BASE}"'|'"${GITEE_BASE}"'|g' \
      "$f"
    rm -f "$f.bak"
  done
  # 自检：清单里的每个 sha256 都必须能在本次 SHA256SUMS 里找到（换源不该动哈希）。
  # 对比对象是 SHA256SUMS 而不是"另一份清单" —— 后者要求先渲染过 github 版，是个顺序依赖，
  # 单跑 `--mirror gitee` 就会假红（2026-12-09 实测踩了一次）。
  for f in mnemo.rb mnemo.json; do
    while IFS= read -r h; do
      grep -q "$h" "$sums" || { echo "✗ $f 里的 sha256 $h 不在 ${sums} 里（换源换错了？）" >&2; exit 1; }
    done < <(grep -oE '[0-9a-f]{64}' "$out/$f")
  done
fi

# 占位没替换干净就是渲染失败（少了哪个平台产物一眼看得见）
if grep -n '@@' "$out/mnemo.rb" "$out/mnemo.json"; then
  echo "✗ 模板占位未全部替换（上面的行）" >&2
  exit 1
fi

# JSON 起码得能被解析（python3 几乎每台开发机都有；没有就跳过）
if command -v python3 >/dev/null 2>&1; then
  python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$out/mnemo.json"
fi

echo "✓ 已渲染（${mirror}）：$out"
ls -1 "$out"
# 这个块是给人看的提示（含反引号），必须用带引号的 EOF：否则反引号会被当成命令替换执行。
cat <<'EOF'

发布（两个渠道**均已上线**，发版后只需更新清单）：

  ⚠ 渠道里放的必须是**从 release 资产取的那份**，别拷本地渲染的（2026-12-09 审查）：
    CI 是唯一发布者，本地产物与 CI 产物因 builtAt 不同而 sha256 不同 ——
    拷本地这份，公式里的哈希就对应不到真正托管的 tar.gz，`brew install` 会直接校验失败。

    # 先等 CI 发完，再取清单（mnemo.json 同理）
    gh release download <tag> --pattern 'mnemo.rb' --pattern 'mnemo.json' --repo <owner>/<repo>

  Homebrew tap（现役：nekoleamo/homebrew-mnemo）
    # 仓库布局：Formula/mnemo.rb（上面下载的那份）
    brew install nekoleamo/mnemo/mnemo         # 装一遍真验 sha256
    # 用户侧同上；升级：brew upgrade mnemo

  Scoop bucket（现役：nekoleamo/scoop-mnemo）
    # 仓库布局：bucket/mnemo.json（上面下载的那份）
    # 用户侧：scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo
    #         scoop install mnemo
EOF
