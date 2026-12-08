#!/usr/bin/env bash
# 打发布产物：交叉编译多平台 + tar.gz + SHA256SUMS，全部落在 dist/<version>/。
#
# 发布本身（建仓库、push、建 release）刻意不在这里做：那一步需要远端地址与令牌，
# 令牌只在你机器上的 local/secrets.env 里，脚本不读凭据（跑 `gitee-release` 那套时
# 由仓库外的入口注入 GITEE_TOKEN）。这个脚本只回答一个问题：**产物长什么样、校验和是多少**。
#
# 用法：
#   scripts/package.sh                 # 版本取自 `git describe --tags`，没有 tag 就是 0.0.1-dev
#   scripts/package.sh v0.0.1          # 指定版本
set -euo pipefail

cd "$(dirname "$0")/.."
ver="${1:-$(git describe --tags --always --dirty 2>/dev/null || echo 0.0.1-dev)}"
# 版本 stamp 只有一个来源（scripts/ldflags.sh）：开发构建走 local/mnemo-dev.sh 也用它，
# 两边拼法不同的话，doctor 的"入口版本对照"比的就是两个口径。
ldflags="$(sh scripts/ldflags.sh "$ver")"
out="dist/${ver}"

# 已有的 RELEASE-NOTES.md 要保住（2026-12-09 踩到）：这个脚本整目录 rm -rf，手写的发布说明
# 会被悄悄删掉，而 `publish.sh` 正是读 dist/<tag>/RELEASE-NOTES.md 当 release notes。
notes_bak=""
if [ -f "$out/RELEASE-NOTES.md" ]; then
  notes_bak="$(mktemp)"
  cp "$out/RELEASE-NOTES.md" "$notes_bak"
fi
rm -rf "$out"
mkdir -p "$out"
if [ -n "$notes_bak" ]; then
  cp "$notes_bak" "$out/RELEASE-NOTES.md"
  rm -f "$notes_bak"
fi
outabs="$(cd "$out" && pwd)"

# 平台矩阵：macOS 与 Linux 是主力，Windows 是"同一台机器上同时用两个系统"的常见情况
# （pi 的会话目录在两端都有）。纯 Go、无 cgo，交叉编译不需要额外工具链。
targets=(
  "darwin/arm64"
  "darwin/amd64"
  "linux/amd64"
  "linux/arm64"
  "windows/amd64"
)

for t in "${targets[@]}"; do
  os="${t%%/*}"
  arch="${t##*/}"
  name="mnemo_${ver}_${os}_${arch}"
  mkdir -p "$out/$name"
  echo "→ $name"
  # -trimpath：产物里不留本机绝对路径；CGO 关掉才能纯静态交叉编译
  # -tags nofips：Go 1.24+ 默认把 FIPS 140-3 模块编进 crypto，本地记忆工具用不到，
  # 关掉省 ~8 MB（24.4 → 16.5 MB，2026-11-28 实测，README 的"≤20 MB"约束靠它才守得住）
  bin="mnemo"
  [ "$os" = "windows" ] && bin="mnemo.exe"   # Windows 上没后缀双击不了
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
    go build -trimpath -tags nofips -ldflags "$ldflags" -o "$out/$name/$bin" ./cmd/mnemo
  # 大小守门：README 承诺"二进制 ≤20 MB"（挂在每个 agent 旁边，不能是第二个 Ollama）。
  # 2026-11-28 之前这条**没有任何检查**，Go 1.24+ 默认编进 FIPS 模块后悄悄涨到 24.4 MB。
  sz=$(wc -c < "$out/$name/$bin")
  if [ "$sz" -gt $((20 * 1024 * 1024)) ]; then
    echo "✗ $name 的二进制 $((sz / 1024 / 1024)) MB，超过 README 承诺的 20 MB" >&2
    echo "  先确认 -tags nofips 还在；再看是不是新依赖带进来的" >&2
    exit 1
  fi
  cp README.md LICENSE scripts/install.sh scripts/install.ps1 "$out/$name/"
  tar -czf "$out/$name.tar.gz" -C "$out" "$name"
  # Windows 再出一份 zip：scoop 的清单只认 zip（tar.gz 要额外的解压器依赖），
  # 包内把 exe 放在根，清单里就能直接写 "bin": "mnemo.exe"。
  if [ "$os" = "windows" ]; then
    ( cd "$out/$name" && zip -q "$outabs/$name.zip" "$bin" )
  fi
  rm -rf "$out/$name"
done

# 安装脚本也放到产物目录根：release 资产里有它，raw.githubusercontent 不通时还能从 release 拿
cp scripts/install.sh scripts/install.ps1 "$out/"

# 校验和文件与产物同目录，`shasum -a 256 -c SHA256SUMS` 可验。
# 安装脚本也要进（2026-12-09 审查）：release 资产里有它们，不写进校验和就等于
# “想校验安装器完整性的人没有官方哈希”。它们虽会随 main 变，但**本次发布的这两个文件**
# 字节是固定的，哈希同样可校验；install.sh 自己只 awk 挑出本平台那一行，多出两行不影响。
( cd "$out" && shasum -a 256 ./*.tar.gz ./*.zip ./install.sh ./install.ps1 > SHA256SUMS )

echo
echo "产物目录：$out"
ls -1sh "$out"
echo
echo "下一步（发布动作刻意不放进本脚本：建 release 不可逆，值得人看一眼产物）："
echo "  1. git tag -a ${ver} -m '...' && git push origin main && git push origin ${ver}"
echo "  2. gh release create ${ver} --title '...' --notes-file /tmp/release-notes-${ver}.md"
echo "       ${out}/*.tar.gz ${out}/*.zip ${out}/SHA256SUMS ${out}/install.sh ${out}/install.ps1"
echo "  3. bash scripts/gen-packaging.sh ${ver}   # 渲染 homebrew formula + scoop 清单（带真实 sha256）"

