#!/usr/bin/env bash
# 发布（维护者用）：建远端仓库（首次）→ 推 main 与 tag → **发布由 CI 完成**。
#
# 为什么发布动作在 CI 而不在这里（2026-12-09 审查 high）：tag push 会触发
# `.github/workflows/release.yml`，它同样 package → 校验 → 渲染 Homebrew/Scoop 清单 → 建 release。
# 两条路径上传**同名资产**，而 scripts/ldflags.sh 把 builtAt 打进二进制 —— 两边字节与 sha256
# 必然不同；谁后传谁赢，清单里的哈希就可能与真正托管的 tar.gz 对不上（`brew install` 直接
# 校验失败，而那正是 README 标 ✅ 的渠道）。现在只有一个发布者：CI。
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
# 本地产物只作前验（编译得过、体积没超、校验和能生成）；真正发布的是 CI 构建的那份。
[ -f "${dist}/SHA256SUMS" ] || echo "⚠ 本地没有 ${dist}/SHA256SUMS：不影响发布（CI 会构建），但少了一次打包前验" >&2

git rev-parse -q --verify "refs/tags/${tag}" >/dev/null || { echo "本地没有 tag ${tag}" >&2; exit 1; }

# 工作树必须干净 —— **无条件**（2026-12-09 审查）：这条以前只在门禁的 else 分支里，
# 于是 `MNEMO_SKIP_PRECHECK=1` 时既不跑门禁、也不查干净度，脏树能把 main 与 tag 一路推上去。
dirty="$(git status --porcelain)"
[ -z "$dirty" ] ||
  { echo "✗ 工作树不干净，先提交（发布说明也要入库，tag 树里才带着它）：" >&2; echo "$dirty" >&2; exit 1; }
# 分支必须是 main —— **无条件**（2026-12-09 审查）：它与"扫不扫泄漏"无关，第 2 步推的是本地
# `main` ref；在 feature 分支上发布时，CI 拿 tag 树发的代码与推上去的 main 不是同一条线。
# 以前这条写在门禁的 else 分支里，`MNEMO_SKIP_PRECHECK=1` 会把它一起跳过。
head_ref="$(git rev-parse --abbrev-ref HEAD)"
[ "$head_ref" = "main" ] ||
  { echo "✗ 当前分支是 ${head_ref}，门禁验的树与推上去的 main 不是同一份。切到 main（或 git checkout -B main）再来" >&2; exit 1; }

# tag 必须指向 HEAD（2026-12-09 审查 medium）：门禁验的是**检出树**，而 CI 用
# `${{ github.ref_name }}` 检出 **tag 树**、连发布说明也从 tag 树里取 —— tag 指向旧提交时，
# 被验的代码和被发布/被扫描的代码不是同一份（实测 v0.5.4 的 tag 就在很旧的提交上，
# 却照样能通过门禁干跑）。
tag_commit="$(git rev-parse "${tag}^{commit}")"
head_commit="$(git rev-parse HEAD)"
tag_short="$(git rev-parse --short "${tag}^{commit}")"
head_short="$(git rev-parse --short HEAD)"
if [ "$tag_commit" != "$head_commit" ]; then
  echo "✗ tag ${tag} 不指向 HEAD（${tag_short} vs ${head_short}）：门禁验的树不是要发布的树。" >&2
  # 已推送的 tag 可能已经挂过 release：强移会让老用户按 tag 取到与托管资产不一致的代码。
  # 所以**只对能确定"本地还没推过"的 tag 建议 tag -f**，其余一律建议发新版本号（2026-12-09 审查）：
  #   - 干跑（没给 --yes）不做任何远端操作（脚本头部的承诺），文案按"可能已发布"给；
  #   - `git ls-remote` 的**退出码**与"输出为空"必须分开判：断网/ssh-agent 未加载/host-key
  #     未确认时它 rc=128，把这种情况当成"远端没有"，就会对已发布的 tag 给出强移建议。
  if [ "$yes" = 1 ] && remote="$(git ls-remote --tags origin "refs/tags/${tag}" 2>/dev/null)"; then
    if [ -n "$remote" ]; then state=pushed; else state=local; fi
  else
    state=unknown
  fi
  case "$state" in
    local)
      echo "  这个 tag 还没推到 origin：重打（git tag -f -a ${tag} -m '...'）后再发；CI 发布的正是 tag 那份代码。" >&2 ;;
    pushed)
      echo "  origin 上已经有 tag ${tag}（可能已发过 release）：别强移公开的 tag —— 老用户按 tag 取到的代码" >&2
      echo "  会与已托管的产物不一致。改发一个新版本号（vX.Y.Z+1）再来；确有把握要覆盖，就手工删远端 tag 再重打。" >&2 ;;
    *)
      echo "  没法确认 origin 上有没有这个 tag（干跑不碰远端，或 ls-remote 失败）：按**已发布**处理 ——" >&2
      echo "  别强移公开的 tag；要覆盖请先手工删远端那个，否则改发一个新版本号。" >&2 ;;
  esac
  exit 1
fi

# 发布说明要在 **tag 树**里（2026-12-09 审查）：CI 从 tag 树取它，只在工作树里看文件的话，
# 未提交的说明照样放行 → CI 退回 --generate-notes，这道硬拦等于没写。
notes_src="docs/releases/${tag}.md"
git cat-file -e "${tag}^{commit}:${notes_src}" 2>/dev/null ||
  { echo "✗ tag ${tag} 里没有发布说明 ${notes_src}（CI 从 tag 树取它，会退回自动生成的说明）。写了并提交、再打 tag" >&2; exit 1; }

# 发布态标记必须清掉（2026-12-11 审查）：release.yml 是 `gh release create --notes-file`，
# 这份文件会**原样**成为 GitHub release 正文 —— 标题里的「（未发布）」会被当成正式说明发出去；
# CHANGELOG 的「## 未发布」同理是"还没转成版本号"的意思，发完版两个版本就并列了。
#
# 判据只有一处（`check-docs-consistency.py --release-ready`），不再在这里写第二份 grep：
# 以前这里两处 grep 的宽严与第 10 项不一致（一处整文件匹配、一处锚行尾），松的会放行
# `## 未发布（v0.5.11）`，紧的把正文里提到「未发布」四字也挡掉。
#
# 另外：**别写 `… | grep -q`**（2026-12-11 审查 medium / shellcheck SC2337）。脚本是
# `set -euo pipefail`，grep -q 命中即退，写端被 SIGPIPE 打断时整条管道返回 141 → if 判 false →
# 标记照常放行。文件小的时候看不出来，一长就会静默失效。
#
# 读工作树不读 tag 树：上面已经无条件要求「工作树干净 + tag 指向 HEAD」，两者等价；
# 而且脚本只读、不改任何东西。
python3 scripts/check-docs-consistency.py --release-ready "${tag}" || {
  echo "✗ 发布态标记没清（见上）：说明标题里的「未发布」会原样成为 release 正文，CHANGELOG 的「## 未发布」要转成「## ${tag} · 日期」。改完提交、再打 tag" >&2
  exit 1
}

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
    # 首次建仓：`gh api user` 是**远端调用**（2026-12-09 审查）——
    #   ① 干跑承诺"不做任何远端操作"，这里以前照样调它；
    #   ② `set -e` + 命令替换失败会让脚本**静默退出**（gh 未登录时 EXIT=1、什么都没打印）。
    # 所以只在真发时问一次，并且显式报错；干跑用占位 slug 把计划打印全。
    if [ "$yes" = 1 ]; then
      if ! owner="$(gh api user -q .login 2>/dev/null)" || [ -z "$owner" ]; then
        echo "✗ 拿不到 gh 的登录名（gh 未登录？先跑 gh auth login，或 git remote add origin <url>）" >&2
        exit 1
      fi
      slug="${owner}/$(basename "$PWD")"
    else
      slug="<owner>/$(basename "$PWD")"
    fi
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

# 步骤 1.5/3：公开门禁（2026-12-08 审查 A5）。
#
# 为什么必须在 push **之前**（以前这个脚本连 precheck 都没调，grep 计数为 0）：
# CI 的红是推完之后才亮的，而公开仓库一旦 push，泄漏就进了历史 —— 删文件不等于删历史，
# 还得 force-push 重写，代价远大于在这里多等十秒。
# 逃生阀只给"确认过、就是要推"的场合，且必须自己看得见那行红字。
if [ "${MNEMO_SKIP_PRECHECK:-0}" = "1" ]; then
  printf '\033[31m⚠ 已跳过公开门禁（MNEMO_SKIP_PRECHECK=1）—— 泄漏风险自负\033[0m\n'
else
  echo "步骤 1.5/3 公开门禁（自检 + 只读扫描）"
  # 工作树干净度在前验段已无条件断言（2026-12-09 审查），这里不再重复。

  # 自检的输出**不能丢进 /dev/null**（2026-12-08 审查）：失败项名在 stdout，吞掉之后
  # 维护者只看到"门禁自检失败"，分不清是规则回归还是环境问题（python3 缺失也落到这里）。
  selftest_log="$(mktemp)"
  if ! python3 scripts/precheck-public.py --selftest >"$selftest_log" 2>&1; then
    rc=$?
    cat "$selftest_log" >&2
    [ "$rc" = "127" ] && echo "✗ 找不到 python3（自检没跑起来，不是门禁红）" >&2
    rm -f "$selftest_log"
    echo "门禁自检失败，已中止发布" >&2
    exit 1
  fi
  rm -f "$selftest_log"
  # --history 必须跟（2026-12-09 审查）：3d 只看工作树，旧 blob 里的私有词会跟着公开，
  # 而七类全绿看不出来。H3 是 WARN 不是 BAD（洗历史要人拍板，不能把发布永久卡死）。
  python3 scripts/precheck-public.py --offline --history || { echo "公开门禁未通过，已中止发布（别推了）" >&2; exit 1; }
fi

# 步骤 1.6/3：产物体积对账 —— README 的体积承诺 ↔ 本地 dist/${tag}（2026-12-10 审查 medium）。
#
# 为什么必须在 push **之前**：release.yml 里那条对账要等 tag 推上去才跑，红了则 release 不建，
# 但 tag 已经公开、本脚本又禁止强移 —— 为一个 0.1 MiB 的文档数字烧一个新版本号。这里验的是
# 同一批数字（同一个脚本、同一段正则），而 tag 还没公开。
# 只跑第 4 项（--artifact-only）：其余各项要跑二进制、读活库，属于开发期体检，不是发布前验。
# 目录用 --dist-dir 显式钉成本次 ${dist}：脚本缺省取"dist/ 下版本号最大"的那个，
# 本地还留着上几版、或发 hotfix（版本号小于已有目录）时会验错产物（2026-12-10 审查 low）。
# 不受 MNEMO_SKIP_PRECHECK 影响 —— 那个逃生阀是给“确认过就要推”的泄漏扫描用的，不是给体积用的。
echo "步骤 1.6/3 产物体积对账（README ↔ ${dist}）"
python3 scripts/check-docs-consistency.py --offline --artifact-only --dist-dir "${dist}" || {
  echo "✗ 产物体积没验成或与 README 不一致（缺 darwin 包也算红）：改 README 或重打产物再打 tag。" >&2
  echo "  此时 tag 还没推，重打代价为零。" >&2
  exit 1
}

echo "步骤 2/3 推 main 与 ${tag}"
run git push -u origin main
run git push origin "${tag}"

echo "步骤 3/3 交给 CI 发布"
cat <<'NOTE'
发布产物由 CI 构建并上传（本地 dist/ 只用来自验，**别手工上传**）：
  为什么：CI 那边也跑 package.sh，而 scripts/ldflags.sh 把 builtAt 打进二进制 ——
  两边的 tar.gz 字节与 sha256 必然不同。两条路同时传同名资产，清单里的哈希就可能
  与真正托管的那份对不上（`brew install` 会直接校验失败）。所以只留一个发布者：CI。

  · 看进度：gh run watch        · 列表：gh run list --workflow=release.yml
  · 发布说明：docs/releases/<tag>.md（入库那份；缺了本脚本在前验就拦下了）
  · 镜像到 Gitee 等：下载 CI 产出的 release 资产再上传，别覆盖 GitHub 上那份
NOTE

# 发布后必须重钉（2026-12-08 审查）：地板身份是「版本 + commit」，新构建与旧成绩全部失配 ——
# doctor 会报"本版本没有成绩、表暂时无法核对"，`--md` 空表、`--write-doc` 拒写。
cat <<'NOTE'

⚠ 发布后必须重钉（新 tag / 新构建 = 地板身份已变，旧成绩全部失配）：
  mnemo bench auto --db <活库> --all --tiers base,pro   # 在册集 × 两档，同一份快照；完了搬回
    （--all 读仓库里的 bench/golden/eval-sets.txt：要在源码树里跑，或加 --dir <评测集目录>）
  mnemo bench baseline --write-doc docs/实测与基线.md
否则 doctor 报「本版本没有成绩、表暂时无法核对」，--md 是空表、--write-doc 拒写。
（纪律见 docs/实测与基线.md 顶部第 4 条。）

⚠ 漏洞上报入口（SECURITY.md 指的那个开关，2026-12-09 审查）：
  gh api repos/<owner>/<repo>/private-vulnerability-reporting   # 期望 {"enabled":true}
  不是 true 就打开（Settings → Code security），否则外部研究者只能开公开 issue。
NOTE

if [ "$yes" = 0 ]; then
  echo
  echo "（干跑结束。确认无误后加 --yes 再执行一次。）"
fi
