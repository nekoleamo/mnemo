#!/usr/bin/env bash
# 把 Homebrew / Scoop 清单渲染好并提交到 tap / bucket（Gitee 默认，`--github` 推 GitHub；可单独重跑）。
#
# 为什么单独成脚本（2026-12-11 审查 medium）：这段逻辑原来只活在 release.yml 的 job 里，
# 而 v0.5.9 实测那一轮它在「渲染清单」这步挂了（`--mirror gitee` 只写 packaging-gitee/，
# 后面那条 diff 对不存在的 packaging/mnemo.rb 报错），于是 Gitee 的两份清单停在上一版；
# 想补就得重跑整个 workflow run，而 `gh run rerun --job` 在 run 未结束时直接拒绝。
# 有了它，错过的清单一条命令补：
#
#   GITEE_TOKEN=… scripts/mirror-manifests.sh v0.5.9              # 现下资产 → 渲染 → 提交 Gitee
#   GITEE_TOKEN=… scripts/mirror-manifests.sh v0.5.9 --dir /tmp/a # 用已下载的资产
#   scripts/mirror-manifests.sh v0.5.9 --github                   # 提交 GitHub 的 tap / bucket
#   scripts/mirror-manifests.sh v0.5.9 --dir /tmp/a --github --dry # 只渲染 + 打印，不推
#
# 为什么两条渠道都要：**渠道不一起更新 = 一半用户装到旧版**（2026-12-13 实测：
# v0.5.12 发完 GitHub 的 tap/bucket 还停在 0.5.11，CI 只镜像 Gitee 那两份）。
# GitHub 侧用当前 git 凭据（`gh auth setup-git` 或 osxkeychain）推，不接收令牌参数。
#
# 环境：
#   GITEE_TOKEN  Gitee 令牌（勾 projects）；Gitee 渠道非 dry 缺了直接报错退出，不静默跳过；
#                --github、以及 host 不是 gitee.com 的自定义基址，既不用也不检查它。
#                **只用于 Gitee**：--github 分支绝不注入它（用 gh auth setup-git / osxkeychain），
#                否则等于把 Gitee 令牌发给 GitHub；凭据只经 Authorization: Basic 头发给
#                host 精确为 gitee.com 的地址（2026-12-15 审查 low：不再拼进 URL）。
#                --github 时若导出了它，会打一行「已忽略」提醒。
#   GITEE_USER   默认 null_593_5354。
#   GITEE_MIRROR_BASE / GH_MIRROR_BASE  镜像基址覆盖（默认 https://gitee.com / https://github.com），
#                只为本地自检存在：用 file:// 裸仓跑一遍非 dry 路径才能验到 commit+push。
#                早先的单变量 MIRROR_BASE 已取消（2026-12-14 审查）：它同时作用于两个渠道，
#                --github 会静默推到 Gitee 基址并打印「已更新」。
#   GH_USER      GitHub 账号；默认 nekoleamo/homebrew-mnemo 里的 nekoleamo。
#   GH_TOKEN     只在没给 --dir 时用来下载 release 资产（gh CLI 自己认）。
#
# 校验（每一步失败就停，别把错清单推上去）：
#   1. 两版清单里的 sha256 必须逐字相同（换源不该动哈希）；
#   2. 每个 sha256 都能在本次 release 的 SHA256SUMS 里找到（gen-packaging.sh 自检）；
#   3. 提交前用 `git status --porcelain` 判"有没有变"，没变就跳过（不产生空提交）。
set -euo pipefail

cd "$(dirname "$0")/.."

# 临时克隆仓必须在**任何**退出路径上都删掉（2026-12-15 审查 medium）：
# bash 的 `trap ... RETURN` 只在函数正常 return 时触发，exit 1 与 set -e 中断都不触发，
# 于是克隆下来的 tap/bucket 留在 /tmp —— 与「失败也要清」的注释意图相反。
cleanups=()
cleanup() { local d; for d in "${cleanups[@]:-}"; do if [ -n "$d" ]; then rm -rf "$d"; fi; done; }
trap cleanup EXIT

host="gitee"
tag="${1:-}"
case "$tag" in
  v[0-9]*) ;;
  *) echo "用法：scripts/mirror-manifests.sh <tag，如 v0.5.9> [--dir <资产目录>] [--dry]" >&2; exit 2 ;;
esac
shift

dir=""
dry=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dir) dir="${2:?--dir 需要值}"; shift 2 ;;
    --github) host="github"; shift ;;
    --dry) dry=1; shift ;;
    *) echo "未知参数：$1" >&2; exit 2 ;;
  esac
done

user="${GITEE_USER:-null_593_5354}"
# 镜像基址按渠道分开（默认 Gitee）：本地用 file:// 裸仓跑一遍非 dry 路径，才能验到 commit+push
# 真的发生了 —— `--dry` 不经过那段，2026-12-11 审查的「漏 git add」正是这样漏过去的。
# 2026-12-14 审查 medium：原来两渠道共用一个 MIRROR_BASE，--github 会静默推到 Gitee 基址。
mirror_base="${GITEE_MIRROR_BASE:-https://gitee.com}"
if [ "$host" = "github" ]; then
  user="${GH_USER:-nekoleamo}"    # nekoleamo/homebrew-mnemo 的 owner
  mirror_base="${GH_MIRROR_BASE:-https://github.com}"
fi

# 令牌只给 gitee.com 本身：只判「含 gitee 子串」的话，https://gitee.example.com 也会被认成 Gitee
# 而把令牌发出去（2026-12-14 审查 medium）。取 authority 的 host 精确比，注入与「缺令牌」两处
# 共用 is_gitee，免得口径分叉。
mirror_host="${mirror_base#*://}"; mirror_host="${mirror_host%%/*}"; mirror_host="${mirror_host##*@}"
is_gitee=0
[ "$host" = "gitee" ] && [ "$mirror_host" = "gitee.com" ] && is_gitee=1
if [ "$host" = "github" ] && [ -n "${GITEE_TOKEN:-}" ]; then
  echo "· 已忽略 GITEE_TOKEN（GitHub 侧用当前 git 凭据：gh auth setup-git / osxkeychain）"
fi

if [ -z "$dir" ]; then
  dir="$(mktemp -d)"
  # 不再单独挂一个 EXIT trap：EXIT 只有一个槽位，第二次 trap 会把上面的 cleanup() 顶掉，
  # 于是 publish() 登记进 cleanups 的含令牌临时仓在默认路径下就不清了（2026-12-15 审查 medium）。
  # 资产目录与临时仓统一交 cleanup() 回收。
  cleanups+=("$dir")
  repo="${GITHUB_REPOSITORY:-$(git remote get-url origin 2>/dev/null | sed -E 's#^.*[:/]([^/]+/[^/]+)(\.git)?$#\1#')}"
  # `\.git` 在贪婪捕获组里不是后缀而是内容：`[^/]+` 能直接吃掉 `mnemo.git`，
  # 于是不带 GITHUB_REPOSITORY 的本地跑永远拿 `owner/name.git` 去查 release（必 404，
  # 2026-12-15 本地补跑 GitHub 清单时实测）。剥后缀要另外显式做。
  repo="${repo%.git}"
  echo "下载 ${tag} 的 release 资产（${repo}）…"
  gh release download "$tag" --repo "$repo" --dir "$dir" --clobber
fi
[ -f "$dir/SHA256SUMS" ] || { echo "缺 $dir/SHA256SUMS：先下载 release 资产，或确认 tag 有产物" >&2; exit 1; }

# 两版都渲染：`--mirror gitee` 只写 packaging-gitee/，不产出 packaging/（2026-12-10 实测踩过）。
bash scripts/gen-packaging.sh "$tag" --dir "$dir" >/dev/null
bash scripts/gen-packaging.sh "$tag" --dir "$dir" --mirror gitee >/dev/null

# 换源不该动哈希：两版清单的 sha256 序列必须逐字相同。
if ! diff -q <(grep -oE '[0-9a-f]{64}' "$dir/packaging/mnemo.rb") \
             <(grep -oE '[0-9a-f]{64}' "$dir/packaging-gitee/mnemo.rb") >/dev/null; then
  echo "✗ 两版清单的 sha256 不一致（换源换错了？）" >&2
  diff <(grep -oE '[0-9a-f]{64}' "$dir/packaging/mnemo.rb") \
       <(grep -oE '[0-9a-f]{64}' "$dir/packaging-gitee/mnemo.rb") >&2 || true
  exit 1
fi
echo "✓ 哈希两版一致（$(grep -cE '[0-9a-f]{64}' "$dir/packaging-gitee/mnemo.rb") 个）"

# Gitee 令牌不进 URL、也不进 argv（2026-12-15 审查 low）：以前拼成 https://user:TOKEN@gitee.com/…
# （凭据落进临时仓 .git/config 与报错回显），换成 `git -c` 后令牌又曝在 ps / procfs 里。
# 现在经 GIT_CONFIG_* 环境变量只对 gitee.com 下发 Authorization: Basic（需 git ≥ 2.31，
# 本机 2.54 实测带头），不写任何配置文件。GitHub 分支 basic 为空、走原样 git。
# Basic 串不再存全局变量（2026-12-15 审查 low）：gitee_git 会被调用多次，没法一上来就
# `unset`，改在函数里用 local 现算，函数返回即丢。
gitee_git() {
  if [ "$is_gitee" = 1 ] && [ -n "${GITEE_TOKEN:-}" ]; then
    local basic
    basic="$(printf '%s:%s' "$user" "$GITEE_TOKEN" | base64 | tr -d '\n')"
    GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0='http.https://gitee.com/.extraheader' \
      GIT_CONFIG_VALUE_0="Authorization: Basic ${basic}" git "$@"
  else
    git "$@"
  fi
}

# publish <仓库> <目标路径> <源文件>
publish() {
  local repo="$1" dst="$2" src="$3" tmp url shown_url
  tmp="$(mktemp -d)"
  # 失败也要清临时目录（.git/config 里已不再存令牌，但临时仓本身也要回收）；
  # 登记给主脚本的 EXIT trap（RETURN 不覆盖 exit/err 路径，2026-12-15 审查 medium）。
  cleanups+=("$tmp")
  # 公开读、令牌写：dry 模式（没有令牌）也要能 clone 下来判断"是不是已经是这一版"。
  url="${mirror_base}/${user}/${repo}.git"
  # 打印用，**永不含凭据**：下面的 error 分支会把 URL 原样写进日志（2026-12-15 审查 high）。
  shown_url="$url"
  # 令牌**只能**给 Gitee：--github 分支用当前 git 凭据（gh auth setup-git / osxkeychain）。
  # 2026-12-13 审查 high：旧条件只判「有令牌且是 https」，不判 host 也不判镜像地址，
  # 于是 `GITEE_TOKEN=… scripts/mirror-manifests.sh v… --github` 会把 Gitee 令牌拼成
  # https://user:<TOKEN>@github.com/...（A 家令牌发给 B 家）；而 URL 内嵌凭据被拒后 git
  # 不再咨询 credential helper，--github 在 clone 步必败（本地 401 mock 实测退出 128）。
  # 判据是 is_gitee（host=gitee 且基址 host 精确等于 gitee.com），不是「含 gitee 子串」；
  # 凭据本身走上面的 auth_cfg 头（gitee_git），URL 里干干净净。
  gitee_git clone -q "$url" "$tmp/repo"
  # 写权限前置探测（2026-12-14 审查 low）：以前非 dry 要 clone、commit 之后才在 push 报
  # 「Authentication failed」，分不清是凭据缺失还是没写权限。`push --dry-run` 只做鉴权与权限
  # 协商、不动远端，失败立刻停。
  # 空仓库（新建的 tap/bucket）还没有 HEAD，`push --dry-run ... HEAD` 会因源引用不存在失败，
  # 预检会把首个清单提交整个挡在门外（2026-12-15 审查 medium）：有提交才探测。
  if [ "$dry" = 0 ] && git -C "$tmp/repo" rev-parse -q --verify HEAD >/dev/null; then
    gitee_git -C "$tmp/repo" push -q --dry-run "$url" HEAD \
      || { echo "✗ 无写权限或凭据不可用：${shown_url}（GitHub 侧先跑 gh auth setup-git；Gitee 侧确认令牌勾了 projects）" >&2; exit 1; }
  fi
  mkdir -p "$(dirname "$tmp/repo/$dst")"
  cp "$src" "$tmp/repo/$dst"
  # 用 git status 判，不用 `git diff --quiet`：目标文件在清单仓里尚不存在时（新建 tap/bucket
  # 或换路径），diff 对未跟踪文件恒返回 0 → 打印"已是本次内容"且不提交，清单永远建不出来。
  if [ -z "$(git -C "$tmp/repo" status --porcelain -- "$dst")" ]; then
    # 跳过也要能核（2026-12-11 审查 low）：只比字节时，清单内容没变而 tag 变了，
    # 读者看到的是一句「已是 ${tag}」—— 而远端那版的真实来历只能靠这条 subject。
    echo "· ${repo}: 清单内容与 ${tag} 渲染结果一致，跳过（远端最后一条：$(git -C "$tmp/repo" log -1 --format='%h %s')）"
    return 0
  fi
  if [ "$dry" = 1 ]; then
    echo "[dry] ${repo}: 会更新 ${dst}（$(wc -l < "$src" | tr -d ' ') 行）"
    return 0
  fi
  # 必须先 add（2026-12-11 审查 high）：`cp` 之后直接 commit，未暂存时 git 返回 1
  # （"nothing added to commit"），set -e 会把整轮推清单中断 —— 而 --dry 不走这段，
  # 自检根本发现不了。抽脚本时就是漏了这行。
  git -C "$tmp/repo" add "$dst"
  git -C "$tmp/repo" -c user.name="mnemo release bot" -c user.email="noreply@localhost" \
    commit -q -m "清单: ${tag}（$( [ "$host" = github ] && echo "哈希取自 release 的 SHA256SUMS" || echo "Gitee 版，由 gen-packaging.sh --mirror gitee 渲染" )）"
  gitee_git -C "$tmp/repo" push -q "$url" HEAD
  echo "· ${repo}: 已更新 $dst"
}

if [ "$dry" = 0 ] && [ "$is_gitee" = 1 ] && [ -z "${GITEE_TOKEN:-}" ]; then
  echo "缺 GITEE_TOKEN（Gitee → 设置 → 私人令牌，勾 projects）。dry 模式不需要令牌。" >&2
  exit 1
fi
[ "$host" = "gitee" ] && [ "$dry" = 1 ] && [ -z "${GITEE_TOKEN:-}" ] && echo "⚠ 没有 GITEE_TOKEN：dry 模式仍能把「该不该推」判出来"

# --github 的写权限探测在 publish 内（clone 后立刻 push --dry-run），失败点不再后移到 push。
if [ "$host" = "github" ]; then
  publish homebrew-mnemo Formula/mnemo.rb "$dir/packaging/mnemo.rb"
  publish scoop-mnemo bucket/mnemo.json "$dir/packaging/mnemo.json"
else
  publish homebrew-mnemo Formula/mnemo.rb "$dir/packaging-gitee/mnemo.rb"
  publish scoop-mnemo bucket/mnemo.json "$dir/packaging-gitee/mnemo.json"
  cat <<'NOTE'

GitHub 侧的两份清单用另一条命令（同一脚本、另一套仓库坐标）：
  scripts/mirror-manifests.sh <tag> --github     # 需要 github.com/nekoleamo/{homebrew-mnemo,scoop-mnemo} 的写权限
NOTE
fi