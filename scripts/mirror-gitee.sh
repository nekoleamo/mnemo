#!/usr/bin/env bash
# 把 GitHub Release 的资产镜像到 Gitee Release（国内下载加速）。
#
# 口径：**GitHub 是唯一事实源，Gitee 是镜像**。这里只做一件事 —— 把同一批字节搬到另一个
# 主机上，让没有代理的用户也能 2 MB/s 下载（实测：GitHub 无代理 5.7 KB/s 未下完，Gitee 2.1 MB/s）。
# 所以：附件必须与 GitHub 那份**字节一致**（sha256 通用），这里**不重新打包**。
#
# 用法：
#   bash scripts/mirror-gitee.sh verify <tag> [产物目录]    # 只回查匿名直链，不需要令牌
#   GITEE_TOKEN=xxx bash scripts/mirror-gitee.sh upload <tag> [产物目录]
#   GITEE_TOKEN=xxx bash scripts/mirror-gitee.sh prune <tag>
#   GITEE_TOKEN=xxx bash scripts/mirror-gitee.sh list <tag>
#   以上任意一条加 --dry      # 只打印会做什么，不发任何改数据的请求
#
# 不给产物目录时，自动从 GitHub Release 下载本次资产（gh release download）——
# 这就是 CI 里的形态：镜像**本次刚发布的**那份，而不是本地刚打的那份（builtAt 不同，sha256 必然不同）。
#
# 令牌纪律：本脚本**只读 env 里的 GITEE_TOKEN**，不读任何 secrets 文件。凭据引入是仓库外的
# 事（本机入口：`bash ~/.pi/agent/local/mnemo-gitee-mirror.sh …`；CI 走 repository secret）。
# 这条边界是有代价换来的：两个机制（仓库脚本只认 env + 凭据引入在仓库外）缺一，令牌就会
# 顺着一条"顺手读一下 secrets"的捷径进到 review 里。
#
# 环境：GITEE_TOKEN（必需，verify 除外）、MNEMO_GITEE_REPO（缺省 null_593_5354/mnemo）、
#      MNEMO_GITEE_KEEP_RELEASES（缺省 2，设 0 = 不清理旧版本附件）
set -euo pipefail
cd "$(dirname "$0")/.."

REPO="${MNEMO_GITEE_REPO:-null_593_5354/mnemo}"
API="https://gitee.com/api/v5/repos/${REPO}"
SITE="https://gitee.com/${REPO}"
TOKEN="${GITEE_TOKEN:-}"
# 令牌守卫放在 need_token 里（2026-12-15 审查 low）：verify / --dry 不需要令牌，
# 不应因 env 里带着奇怪令牌而拦下免凭据路径。
KEEP="${MNEMO_GITEE_KEEP_RELEASES:-2}"

DRY=0
args=()
for a in "$@"; do
  case "$a" in
    --dry) DRY=1 ;;
    *) args+=("$a") ;;
  esac
done
set -- "${args[@]:-}"

cmd="${1:-}"
tag="${2:-}"
dir="${3:-}"

usage() {
  cat >&2 <<'EOF'
用法:
  bash scripts/mirror-gitee.sh verify <tag> [产物目录]        # 不需要令牌
  GITEE_TOKEN=xxx bash scripts/mirror-gitee.sh upload <tag> [产物目录]
  GITEE_TOKEN=xxx bash scripts/mirror-gitee.sh prune <tag>
  GITEE_TOKEN=xxx bash scripts/mirror-gitee.sh list <tag>
  任意一条加 --dry（只打印，不改远端）
环境: GITEE_TOKEN、MNEMO_GITEE_REPO（缺省 null_593_5354/mnemo）、MNEMO_GITEE_KEEP_RELEASES（缺省 2）
EOF
  exit 2
}
[ -n "$cmd" ] && [ -n "${tag}" ] || usage
command -v curl >/dev/null || { echo "需 curl" >&2; exit 1; }
command -v jq >/dev/null || { echo "需 jq（brew install jq / apt install jq）" >&2; exit 1; }

say() { printf '%s\n' "$*"; }
run() { # 会改远端的命令一律过这里：--dry 时只打印
  if [ "$DRY" = 1 ]; then
    say "  [dry] $*"
    return 0
  fi
  "$@"
}

# 令牌格式守卫（2026-12-15 审查 medium）：下沉到 api_curl 这个唯一出口 + need_token，
# 新增 TOKEN 消费路径不会再漏防。白名单而不是黑名单（2026-12-15 审查 low）：Gitee 令牌是
# hex 串，只认 [0-9A-Za-z]，换行/CR/引号/反斜杠/tab 等 curl 配置元字符一并拒掉。
# 空令牌不查（verify 等免凭据路径）。
require_token_shape() {
  case "${TOKEN}" in
    *[!0-9A-Za-z]*)
      echo "GITEE_TOKEN 含非字母数字字符 —— 不像正常令牌，拒绝使用（防 curl 配置注入）。" >&2
      exit 1 ;;
  esac
}

need_token() {
  [ -n "${TOKEN}" ] || {
    # 缺凭据要**显式报错**：镜像没跑却 exit 0，等于让"国内可以下载"这句话变成一句谎
    # （与 doc-30 静默过期是同一类失效模式）。
    echo "缺 GITEE_TOKEN：本机用 ~/.pi/agent/local/mnemo-gitee-mirror.sh 注入，CI 用 repository secret。" >&2
    echo "（本脚本只认 env，不读任何 secrets 文件 —— 这是刻意的边界）" >&2
    exit 1
  }
  require_token_shape
}

# 外部输入回显（2026-12-15 审查 low）：剔除控制字符 + 把 `::` 中和成全角（Actions runner 解析
# `::word::` 工作流命令，而 `::` 本身不属控制字符，光 tr+cut 拦不住）+ 截断。
safe_echo() { printf '%s' "$1" | tr -d '\000-\037\177' | cut -c1-40 | sed 's/::/：：/g'; }

# 本 tag 允许出现在 Release 上的资产形状。
# 为什么要有白名单：产物目录可能被复用，上一次的包留在里面就会被传进**本 tag** 的 Release，
# 页面上出现"v0.5.6 挂着 v0.5.4 的包"，用户装到旧版本。宁可停下也不静默跳过。
belongs_to_tag() {
  case "$1" in
    SHA256SUMS|install.sh|install.ps1|mnemo.rb|mnemo.json|RELEASE-NOTES.md) return 0 ;;
    mnemo_"${tag}"_*.tar.gz|mnemo_"${tag}"_*.zip) return 0 ;;
    *) return 1 ;;
  esac
}

# 资产来源：给了目录就用目录；否则从 GitHub Release 拉（CI 的形态）。
resolve_dir() {
  if [ -n "${dir}" ]; then
    [ -d "${dir}" ] || { echo "产物目录不存在：${dir}" >&2; exit 1; }
    return 0
  fi
  command -v gh >/dev/null || { echo "没给产物目录，且没有 gh 可以从 GitHub Release 取资产" >&2; exit 1; }
  dir="$(mktemp -d)"
  trap 'rm -rf "${dir}"' EXIT
  local gh_repo="${MNEMO_GH_REPO:-nekoleamo/mnemo}"
  say "从 GitHub Release ${tag} 取资产（${gh_repo}）…"
  if [ "$DRY" = 1 ]; then
    say "  [dry] gh release download ${tag} --repo ${gh_repo} --dir ${dir}"
  else
    gh release download "${tag}" --repo "${gh_repo}" --dir "${dir}" >/dev/null || {
      echo "取不到 GitHub Release ${tag} 的资产（tag 还没发？）" >&2
      exit 1
    }
  fi
}

collect() {
  [ -d "${dir:-}" ] || return 0
  find "${dir}" -maxdepth 1 -type f \( -name 'mnemo_*.tar.gz' -o -name 'mnemo_*.zip' \
       -o -name 'SHA256SUMS' -o -name 'install.sh' -o -name 'install.ps1' \
       -o -name 'mnemo.rb' -o -name 'mnemo.json' -o -name 'RELEASE-NOTES.md' \) 2>/dev/null | sort
}

collect_checked() {
  local f name bad=0
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    name="$(basename "$f")"
    if belongs_to_tag "${name}"; then
      echo "$f"
    else
      echo "  拒绝（不属于 ${tag}）：${name}" >&2
      bad=1
    fi
  done <<< "$(collect)"
  [ "$bad" = 0 ] || { echo "产物目录里有其它版本的残留包 —— 清掉再跑（它们会被传进本 tag 的 Release）" >&2; exit 1; }
}

# Gitee API 令牌不进 URL、也不进 argv（2026-12-15 审查 low）：以前拼成 `?access_token=$TOKEN`
# （会落进服务端/代理访问日志，且 `curl -v` / 报错回显里也会带出来），换成 `-H "…"` 又会
# 曝在 ps 里。现在走 `Authorization: Bearer`（Gitee API v5 支持；2026-12-15 拿真令牌实测 200/401），
# 且由 `--config -` 从 stdin 下发请求头。TOKEN 为空时不发头（verify 路径不需要凭据）。
api_curl() {
  if [ -n "${TOKEN}" ]; then
    require_token_shape # 单一拦截点：任何带令牌的请求都过这里
    local tok_cfg="${TOKEN//\\/\\\\}"
    tok_cfg="${tok_cfg//\"/\\\"}"
    curl -sS --config - "$@" <<EOF
header = "Authorization: Bearer ${tok_cfg}"
EOF
  else
    curl -sS "$@"
  fi
}
api_json() { api_curl -fsS --max-time 60 "$@"; }

release_id() { # tag 不存在则创建；--dry 时只打印
  local id
  if [ "$DRY" = 1 ]; then
    say "  [dry] 查（不存在则建）Gitee Release ${tag}"
    printf 'dry-release-id'
    return 0
  fi
  id="$(api_json "$API/releases/tags/${tag}" | jq -r '.id' 2>/dev/null || true)"
  if [ -z "${id}" ] || [ "${id}" = "null" ]; then
    id="$(api_json -X POST "$API/releases" \
            -d "tag_name=${tag}" -d "name=mnemo ${tag}" \
            -d "body=自动镜像自 GitHub Release ${tag}（GitHub 仍是唯一事实源，哈希两边通用）。" \
            -d "target_commitish=main" | jq -r '.id')"
    # 提示必须走 stderr（2026-12-10 实测）：函数是 `id="$(release_id)"` 被捕获的，
    # say 走 stdout 就会把这句话拼进 id → 后续 URL 变成
    # `…/releases/已在 Gitee 创建…/attach_files`，curl 报“Malformed input to a URL function”，
    # 而前面几步都是 `|| true`，表现为"清理说成功、上传全失败"。
    say "已在 Gitee 创建 Release ${tag}（id=${id}）" >&2
  fi
  # 只认纯数字：上面那条坑就是靠这行提前把“id 里掺了汉字”变成一句人话
  case "${id}" in
    '' | *[!0-9]*)
      echo "取不到 Release id（需 projects 权限；拿到的是 $(safe_echo "${id:-<空>}")）" >&2
      exit 1
      ;;
  esac
  printf '%s' "${id}"
}

attachment_id_of() { # <release_id> <文件名>；jq 里必须用变量传参（直接写 $2 是 shell 位置参数）
  api_json "$API/releases/$1/attach_files" \
    | jq -r --arg n "$2" '.[] | select(.name == $n) | .id' | head -1
}

link_of() { printf '%s/releases/download/%s/%s' "$SITE" "${tag}" "$1"; }

# verify 的判据必须写 200|206：**Gitee 附件不支持 Range**（-r 0-0 返回 200 而不是 206），
# 只认 206 会把整批附件误判成"全挂"。这条 2026-12-09 实测过，别再改回单值。
verify() {
  local f name code fail=0
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    name="$(basename "$f")"
    code="$(curl -sS -L -r 0-0 -o /dev/null -w '%{http_code}' --max-time 60 "$(link_of "${name}")" || echo 000)"
    printf '  %s  %s\n' "${code}" "$(link_of "${name}")"
    case "${code}" in 200|206) ;; *) fail=1 ;; esac
  done <<< "$(collect)"
  [ "$fail" = 0 ] || { echo "有附件的匿名直链拿不到 200/206 —— 检查仓库是否公开、附件是否传成功" >&2; return 1; }
}

# prune_old_releases：跨 Release 只保留最近 N 个版本的附件（默认 2）。
# 为什么：Gitee 仓库附件有**总配额 1 GiB**，mnemo 每次发版约 66 MB，十来个版本就填满，
# 之后上传直接被拒（HTTP 400「超出仓库附件配额」）。只删附件、不删 Release：
# 旧版本页面留着，从旧链接进来的人能看到"附件已清理，请到 GitHub 下载"而不是 404。
prune_old_releases() {
  [ "${KEEP}" -gt 0 ] 2>/dev/null || { say "  MNEMO_GITEE_KEEP_RELEASES=${KEEP}（非法，跳过清理）"; return 0; }
  if [ "$DRY" = 1 ]; then
    say "  [dry] 清理旧版本附件：保留最近 ${KEEP} 个版本的 Release 附件（只删附件，不删 Release）"
    return 0
  fi
  local keep_tags
  keep_tags="$(api_json "$API/releases?per_page=100" \
    | jq -r --arg t "${tag}" '[.[] | .tag_name]
             | map(select(test("^v?[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.]+)?$")))
             | sort_by(sub("^v"; "") | [ (split("-")[0] | split(".") | map(tonumber)),
                                         (if test("-") then 0 else 1 end) ])
             | reverse | .[0:'"${KEEP}"'] | join("\n")')"
  [ -n "$keep_tags" ] || { say "  取不到可解析的版本列表（跳过清理）"; return 0; }
  local rid old_tag n aid
  while IFS= read -r rid; do
    # rid/aid 来自 API 响应、会内插进 DELETE URL（2026-12-15 审查 low）：只认纯数字，
    # 其它形状跳过并告警（正常 API 不会给出非数字，防的是接口异常/被投毒）。
    case "$rid" in '' | *[!0-9]*) echo "::warning::Gitee 返回了非数字 Release id（$(safe_echo "${rid:-<空>}")），跳过该条清理" >&2; continue ;; esac
    old_tag="$(api_json "$API/releases/$rid" | jq -r '.tag_name')"
    # 别用 `printf … | grep -q`（SC2337）：脚本是 set -euo pipefail，grep -q 命中即退，
    # 写端被 SIGPIPE 打断时整条管道返回 141 → 条件判 false → "要保留的 tag"被当成要清掉。
    grep -qx -- "$old_tag" <<< "$keep_tags" && continue
    n="$(api_json "$API/releases/$rid/attach_files" | jq -r 'length')"
    [ "${n:-0}" -gt 0 ] || continue
    while IFS= read -r aid; do
      [ -n "$aid" ] || continue
      case "$aid" in *[!0-9]*) echo "::warning::Gitee 返回了非数字附件 id（$(safe_echo "${aid}")），跳过删除" >&2; continue ;; esac
      api_json -X DELETE "$API/releases/$rid/attach_files/$aid" >/dev/null 2>&1 || true
    done < <(api_json "$API/releases/$rid/attach_files" | jq -r '.[].id')
    say "  已清理旧版本附件：$(safe_echo "${old_tag}")（$n 件，Release 页保留）"
  done < <(api_json "$API/releases?per_page=100" \
            | jq -r --arg t "${tag}" '.[] | select(.tag_name != $t)
                     | select(.tag_name | test("^v?[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.]+)?$"))
                     | .id')
}

# prune_foreign：本 Release 上**存在但不属于本 tag** 的附件一律删掉（自愈用）。
prune_foreign() {
  local rid="$1" name aid
  if [ "$DRY" = 1 ]; then
    say "  [dry] 清理本 Release 上不属于 ${tag} 的残留附件"
    return 0
  fi
  # rid 会内插进 DELETE/查询 URL（2026-12-15 审查 low 同款）：只认纯数字，否则 fail-closed
  # （2026-12-15 审查 low：静默跳过是失效模式，API 异常要显式报错而不是当作"没东西可清"）。
  case "$rid" in '' | *[!0-9]*) echo "release id 非数字（$(safe_echo "${rid:-<空>}")），拒绝清理残留附件" >&2; exit 1 ;; esac
  while IFS= read -r name; do
    [ -n "${name}" ] || continue
    belongs_to_tag "${name}" && continue
    aid="$(attachment_id_of "$rid" "${name}" || true)"
    if [ -n "$aid" ]; then
      case "$aid" in *[!0-9]*) echo "::warning::Gitee 返回了非数字附件 id（$(safe_echo "${aid}")），跳过删除" >&2; continue ;; esac
      api_json -X DELETE "$API/releases/$rid/attach_files/$aid" >/dev/null
      say "  已清理不属于本 tag 的附件：$(safe_echo "${name}")"
    fi
  done < <(api_json "$API/releases/$rid/attach_files" | jq -r '.[].name')
}

case "$cmd" in
  upload)
    # --dry 不需要令牌（它的用途就是"先看会做什么"），但必须把"真跑会缺凭据"说出来 ——
    # 预演一路全绿然后真跑失败，是最容易让人以为镜像已经好了的那种失败。
    [ "$DRY" = 1 ] || need_token
    if [ "$DRY" = 1 ] && [ -z "${dir}" ]; then
      # dry 不真下资产：列一遍 GitHub Release 上**会**被搬走的那几件（只读查询）。
      gh_repo="${MNEMO_GH_REPO:-nekoleamo/mnemo}"
      say "[dry] 来源：gh release download ${tag} --repo ${gh_repo}（本次发布的资产，不重新打包）"
      if command -v gh >/dev/null && gh release view "${tag}" --repo "${gh_repo}" --json assets \
           --jq '.assets[].name' >/tmp/.mnemo-assets 2>/dev/null; then
        say "[dry] GitHub 侧 $(wc -l </tmp/.mnemo-assets | tr -d ' ') 件资产；按白名单搬走："
        while IFS= read -r n; do
          case "$n" in
            SHA256SUMS|install.sh|install.ps1|mnemo.rb|mnemo.json|RELEASE-NOTES.md) say "  - $n" ;;
            "mnemo_${tag}_"*) say "  - $n" ;;
            *) say "  - $n ← 不在白名单，跳过" ;;
          esac
        done </tmp/.mnemo-assets
        rm -f /tmp/.mnemo-assets
      else
        say "[dry] （本地没有 gh 或查不到该 Release：真跑时会现场下载）"
      fi
      say "[dry] 顺序：prune_old_releases（配额，必须在上传之前）→ prune_foreign → 上传 → 匿名回查 200|206"
      if [ -z "${TOKEN}" ]; then
        say "[dry] ⚠ 未注入 GITEE_TOKEN：真跑会在上传那步报「缺凭据」并退出，不会静默成功"
      fi
      exit 0
    fi
    resolve_dir
    files="$(collect_checked)"
    [ -n "$files" ] || { echo "没有可镜像的资产（产物目录 ${dir} 里没有 mnemo_${tag}_* 等文件）" >&2; exit 1; }
    if [ "$DRY" = 1 ]; then
      say "[dry] 目标：$SITE/releases/download/${tag}/"
      say "[dry] 资产白名单（${tag}）：SHA256SUMS / install.sh / install.ps1 / mnemo.rb / mnemo.json / RELEASE-NOTES.md / mnemo_${tag}_*"
      say "[dry] 待上传 $(printf '%s\n' "$files" | wc -l | tr -d ' ') 件："
      printf '%s\n' "$files" | while IFS= read -r f; do say "  - $(basename "$f")"; done
      say "[dry] 顺序：prune_old_releases（配额，必须在上传之前）→ prune_foreign → 上传 → 匿名回查"
      if [ -z "${TOKEN}" ]; then
        say "[dry] ⚠ 未注入 GITEE_TOKEN：真跑会在上传那步报「缺凭据」并退出，不会静默成功"
      fi
      exit 0
    fi
    id="$(release_id)"
    prune_old_releases
    prune_foreign "${id}"
    body="$(mktemp)"; trap 'rm -f "$body"' EXIT
    while IFS= read -r f; do
      [ -n "$f" ] || continue
      name="$(basename "$f")"
      old="$(attachment_id_of "${id}" "${name}" || true)"
      if [ -n "$old" ]; then
        case "$old" in *[!0-9]*) echo "::warning::Gitee 返回了非数字附件 id（$(safe_echo "${old}")），跳过删旧" >&2; old="" ;; esac
      fi
      if [ -n "$old" ]; then
        api_json -X DELETE "$API/releases/${id}/attach_files/$old" >/dev/null
        say "  旧附件已删除：${name}"
      fi
      say "  上传 ${name}（$(wc -c < "$f" | tr -d ' ') 字节）…"
      ok=0
      for attempt in 1 2 3; do
        # 失败时必须读响应体：Gitee 的"配额已满"只在 body 里写着，不读就只能对着
        # 一句"上传失败"猜（2026-10-06 在另一个仓库上踩过）。
        if code="$(api_curl --max-time 900 --connect-timeout 30 -o "$body" -w '%{http_code}' \
             -X POST "$API/releases/${id}/attach_files" -F "file=@$f")" \
           && [ "${code:-0}" -ge 200 ] && [ "${code:-0}" -lt 300 ]; then
          ok=1; break
        fi
        say "  第 $attempt 次上传失败（HTTP ${code:-?}）"
        if grep -q '配额' "$body" 2>/dev/null; then
          say "  ⇒ Gitee 附件配额已满；GitHub 侧不受影响。清旧版本附件后重跑（默认只留最近 ${KEEP} 版）"
          break
        fi
        head -c 200 "$body" >&2 || true; echo >&2
        sleep 5
      done
      [ "$ok" = 1 ] || { echo "上传失败：${name}（三次都未成功）" >&2; exit 1; }
    done <<< "$files"
    say "上传完成，回查匿名直链："
    verify || exit 1
    ;;
  verify)
    resolve_dir
    verify
    ;;
  prune)
    need_token
    id="$(release_id)"
    prune_old_releases
    prune_foreign "${id}"
    ;;
  list)
    need_token
    id="$(release_id)"
    api_json "$API/releases/${id}/attach_files" | jq -r '.[] | "\(.id)\t\(.name)"'
    ;;
  *) usage ;;
esac