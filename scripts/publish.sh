#!/usr/bin/env bash
# 发布（维护者用）：建远端仓库 → 推 main 与 tag → 上传 dist 产物做成 release。
#
# **默认是干跑**：不带 --yes 只打印将要执行的命令，不做任何远端操作。
# 原因很直白——这条链一步走错就是「不可逆的公开」：推上去的提交与产物会留在别人的缓存里。
#
# 用法：
#   scripts/package.sh v0.0.1          # 先打产物与校验和（必需）
#   scripts/publish.sh v0.0.1          # 干跑：看要执行什么
#   scripts/publish.sh v0.0.1 --yes    # 真发
#
# 环境：
#   gh 已登录（GitHub）→ 用它建仓库与 release；或自备 origin（git remote add）。
#   要发 Gitee，先配好 origin 再跑本脚本（建仓库这一步不代劳，Gitee 的令牌走仓库外的入口注入）。
set -euo pipefail

cd "$(dirname "$0")/.."

tag="${1:-}"
if [ -z "$tag" ]; then
  echo "用法：scripts/publish.sh <vX.Y.Z> [--yes]" >&2
  exit 2
fi
yes=0
[ "${2:-}" = "--yes" ] && yes=1

dist="dist/${tag}"
[ -d "$dist" ] || { echo "找不到产物目录 ${dist}，先跑 scripts/package.sh ${tag}" >&2; exit 1; }
[ -f "${dist}/SHA256SUMS" ] || { echo "缺 ${dist}/SHA256SUMS" >&2; exit 1; }
git rev-parse -q --verify "refs/tags/${tag}" >/dev/null || { echo "本地没有 tag ${tag}" >&2; exit 1; }
[ -z "$(git status --porcelain)" ] || { echo "工作树不干净，先提交或 stash" >&2; exit 1; }

remote_url="$(git remote get-url origin 2>/dev/null || true)"
repo_slug=""
if [ -n "$remote_url" ]; then
  # git@github.com:owner/name.git 或 https://host/owner/name.git → owner/name
  # BSD sed（macOS）不支持惰性量词 `+?`，这里用贪婪匹配 —— 末尾永远是 `.git` 或无后缀，
  # 贪婪到最后一个 `/` 不会把 owner/name 拆错。
  repo_slug="$(echo "$remote_url" | sed -E 's#^.*[:/]([^/]+/[^/]+)(\.git)?$#\1#')"
fi

run() {
  if [ "$yes" = 1 ]; then
    echo "+ $*"
    "$@"
  else
    echo "  $*"
  fi
}

echo "版本   ${tag}"
echo "产物   $(ls -1 "${dist}" | tr '\n' ' ')"
echo "远端   ${remote_url:-<无 origin>}"
echo

if [ -z "$repo_slug" ]; then
  if command -v gh >/dev/null; then
    slug="$(gh api user -q .login)/$(basename "$PWD")"
    echo "步骤 1/3 建仓库 ${slug}（public）"
    run gh repo create "$slug" --public --source=. --remote=origin --description "本地优先的 agent 记忆层"
    repo_slug="$slug"
  else
    echo "既没有 origin，也没有 gh：先 git remote add origin <url>" >&2
    exit 1
  fi
else
  echo "步骤 1/3 远端已存在：${repo_slug}"
fi

echo "步骤 2/3 推 main 与 ${tag}"
run git push -u origin main
run git push origin "${tag}"

echo "步骤 3/3 建 release 并上传产物"
# 发布说明：默认用同目录的 dist/<tag>/RELEASE-NOTES.md（由维护者先写好），没有就退回一句占位。
# 产物要**全传**：tar.gz + Windows zip + 两个安装脚本 + 校验和 —— 少传 zip 会让 Windows 用户
# 只能自己解 tar.gz（实测踩过）。
assets=()
for f in "${dist}"/*.tar.gz "${dist}"/*.zip "${dist}/SHA256SUMS" "${dist}/install.sh" "${dist}/install.ps1"; do
  [ -e "$f" ] && assets+=("$f")
done
notes="${RELEASE_NOTES:-${dist}/RELEASE-NOTES.md}"
if command -v gh >/dev/null 2>&1; then
  if [ "$yes" = 1 ]; then
    if [ -f "$notes" ]; then
      gh release create "${tag}" "${assets[@]}" --title "mnemo ${tag}" --notes-file "$notes"
    else
      gh release create "${tag}" "${assets[@]}" --title "mnemo ${tag}" --notes-file /dev/stdin <<'NOTE'
详见 docs/ 与 README。产物为纯静态二进制，解包后 `./mnemo init && ./mnemo index` 即可。
NOTE
    fi
  else
    echo "  gh release create ${tag} ${assets[*]} --title \"mnemo ${tag}\" --notes-file ${notes}"
  fi
else
  echo "  没有 gh：到托管平台手动建 release ${tag}，上传 ${dist}/*.tar.gz 与 SHA256SUMS"
fi

if [ "$yes" = 0 ]; then
  echo
  echo "（干跑结束。确认无误后加 --yes 再执行一次。）"
fi
