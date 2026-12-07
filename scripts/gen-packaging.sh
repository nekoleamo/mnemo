#!/usr/bin/env bash
# 渲染分发清单：Homebrew formula + Scoop manifest，sha256 全部取自真实产物。
#
# 用法：
#   bash scripts/gen-packaging.sh v0.1.0          # 读 dist/v0.1.0/SHA256SUMS，写到 dist/v0.1.0/packaging/
#   bash scripts/gen-packaging.sh v0.1.0 --dir d  # 指定产物目录
#
# 为什么单独一步而不是塞进 package.sh：产物（二进制）与**分发渠道**是两件事 ——
# 产物错了要重打，清单错了只改一行 hash。而且这一步要先有 SHA256SUMS 才能跑。
set -euo pipefail

cd "$(dirname "$0")/.."

ver="${1:?用法: scripts/gen-packaging.sh vX.Y.Z [--dir 产物目录]}"
shift || true
dir="dist/${ver}"
while [ $# -gt 0 ]; do
  case "$1" in
  --dir) dir="${2:?--dir 需要值}"; shift 2 ;;
  *) echo "未知参数：$1" >&2; exit 2 ;;
  esac
done

sums="$dir/SHA256SUMS"
[ -f "$sums" ] || { echo "✗ 找不到 $sums（先跑 scripts/package.sh ${ver}）" >&2; exit 1; }

# sha256_of <产物名>：从 SHA256SUMS 里取（格式 "<hash>  ./<name>"，两种写法都认）
sha256_of() {
  local name="$1" h
  h="$(awk -v n="$name" '$2 == n || $2 == "./" n { print $1 }' "$sums")"
  [ -n "$h" ] || { echo "✗ SHA256SUMS 里没有 $name" >&2; exit 1; }
  printf '%s\n' "$h"
}

v="${ver#v}" # formula / manifest 里的 version 不带 v
out="$dir/packaging"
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

# 占位没替换干净就是渲染失败（少了哪个平台产物一眼看得见）
if grep -n '@@' "$out/mnemo.rb" "$out/mnemo.json"; then
  echo "✗ 模板占位未全部替换（上面的行）" >&2
  exit 1
fi

# JSON 起码得能被解析（python3 几乎每台开发机都有；没有就跳过）
if command -v python3 >/dev/null 2>&1; then
  python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$out/mnemo.json"
fi

echo "✓ 已渲染："
ls -1 "$out"
cat <<EOF

发布（两个渠道都还没上线，这是上线时要做的动作）：

  Homebrew tap
    brew tap-new nekoleamo/tap                 # 一次性
    cp $out/mnemo.rb "\$(brew --repository)/Library/Taps/nekoleamo/homebrew-tap/Formula/"
    brew install --build-from-source nekoleamo/tap/mnemo   # 本地验一遍
    # 然后把这个文件提到 github.com/nekoleamo/homebrew-tap 仓库

  Scoop bucket
    # 把 $out/mnemo.json 提到 github.com/nekoleamo/scoop-bucket 仓库的 bucket/ 下
    scoop install mnemo                        # 用户侧（先 scoop bucket add <你的 bucket 名> ...）
EOF
