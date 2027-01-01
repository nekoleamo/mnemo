#!/usr/bin/env python3
"""转公开预检：把「能不能把这个仓库丢到公开」变成一条命令。

为什么要有它（2026-12-06）：转公开的检查清单一直是**文档里的一段一段 shell**（见转公开清单 §三），每次都是手敲/复制，
于是每次都漏点什么 —— 例如 `bench/golden/*.jsonl` 被 `git add -f` 一次就会带着真实题面进历史，
那种错误事后只能靠 filter-repo 洗。这里把清单固化成可复跑的检查，**只报告，不改仓库、不碰远端**。

七类检查（每类一组规则，命中即报）：
  1. 跟踪文件卫生 —— 库/日志/密钥文件/真机评测集有没有被 add 进来
  2. `.gitignore` 覆盖 —— 上面那几类**必须**在忽略规则里（防下一次误 add）
  3. 个人痕迹 —— 家目录、私有 Plan 路径、私有项目名、旧系统名
  4. 会话 id —— 真实 pi 会话的 8 位前缀（白名单：本仓库自己的假值 `01a0000x`）
  5. 密钥形态 —— `sk-` / `ghp_` / `AKIA` / 私钥块 / Slack / Google
  6. 许可与社区文件 —— LICENSE 内容、CONTRIBUTING、SECURITY、`go.mod` 模块路径
  7. 安装链 —— README/install.sh 里的下载 URL 匿名（无 token）能不能拿到

用法：
  python3 scripts/precheck-public.py                 # 七类全跑，人读
  python3 scripts/precheck-public.py --json          # 机器读
  python3 scripts/precheck-public.py --history       # 另加历史扫描（慢：全历史 blob + git grep）
  python3 scripts/precheck-public.py --offline       # 跳过第 7 类（没网时）
  python3 scripts/precheck-public.py --selftest      # 自检：喂夹具，断言规则真的会报（不用 git 库）

退出码：0 = 无 ❌；1 = 有 ❌（⚠ 不影响退出码，但请读一眼）。
"""
import argparse
import json
import os
import re
import subprocess
import sys
import urllib.request

OK, WARN, BAD, INFO = "ok", "warn", "bad", "info"
ICON = {OK: "✅", WARN: "⚠️ ", BAD: "❌", INFO: "ℹ️ "}

# 仓库主人（GitHub 用户名）只允许出现在模块路径与依赖清单里 —— 别处出现都该被问一句。
# 名字从 `go.mod` 现读，**不写死在源码里**：这份脚本本身会随仓库公开。
IDENT_ALLOW = ("go.mod", "go.sum")

# 仓库主人的名字出现在这些**形状**里是公开信息（模块路径 / raw 徽章 / homebrew tap），
# 出现在别处就是本机痕迹。形状而不是字面串：改名、换 fork 之后判据仍成立。
OWNER_PUBLIC_SHAPES = (
    "github.com/{owner}/",
    "githubusercontent.com/{owner}/",
    "{owner}/{repo}",   # 安装命令里的 `--repo <owner>/<repo>`、`git@github.com:<owner>/<repo>`
    "{owner}/tap",
    "{owner}/homebrew-{repo}",   # tap 仓库：nekoleamo/homebrew-mnemo
    "{owner}/scoop-{repo}",      # bucket 仓库：nekoleamo/scoop-mnemo
    "{owner}.github.io/",        # GitHub Pages 站点：<owner>.github.io/<repo>/
)
HOME_DIR = os.path.expanduser("~")
# 家目录那两条规则加了 IGNORECASE 之后与公开站点的 `/users/<owner>` 路径同形：
# `api.github.com/users/<owner>`（标准 REST 路径）、网页版 `github.com/users/<owner>`、
# 以及 gitee/gitlab 等托管站点的同名路径里的 `/users/` 不是本机痕迹，命中一次整次发布
# 就判 BAD（2026-12-31 审查）。
#
# 豁免只认**枚举的公开站点**（USERS_URL_HOSTS），不按「任意域名 /users/」放宽 ——
# 后者会把 `evilgithub.com/users/<owner>` 这类恶意串一起放行（自检反例钉着，
# 2027-01-01 债务：users-github-com）。
USERS_URL_HOSTS = (
    "github.com", "api.github.com", "gitee.com", "gitlab.com",
    "bitbucket.org", "codeberg.org", "git.sr.ht",
)
# 豁免写成两条定长反向断言（`(?<!...)` 只吃定长）：
#   - 前面紧跟任一公开站点域名 → 豁免（一组负向 lookbehind 取交，就是“不是其中任何一个”）；
#   - 但若站点域名前面又紧跟着域名字符（`evilgithub.com`）→ 不豁免（旧版只看前 10 个
#     字符恰为 `github.com`，恶意子域串也放行）；子域 `api.github.com` 前是 `.`，仍豁免。
# 工作树（:private_markers 的 home_dir_rules）与 H3 历史扫描共用同一份，避免两套口径再漂移
# （2027-01-01 债务：users-url-h3）。
USERS_URL_EXEMPT = (
    "(?:"
    + "".join(r"(?<!" + re.escape(h) + ")" for h in USERS_URL_HOSTS)
    + r"|(?<=[A-Za-z0-9-]github\.com))"
)


def h3_home_ere(owner):
    """H3 家目录形态的粗筛 ERE：要覆盖 home_dir_rules 两条规则的全部形态
    （`Users[/\\]<owner>` 与 HOME_DIR 字面量，2027-01-01 债务）。"""
    return "|".join([r"Users[\\/]" + re.escape(owner), re.escape(HOME_DIR)])


def home_dir_rules(owner):
    """家目录形态的（名字, 正则）表：工作树第 3 条与 H3 历史扫描**共用同一份**。

    为什么不各写一套（2027-01-01 债务：users-url-h3）：H3 的 grep 是 ERE，不支持
    lookbehind，以前两边各拼各的 —— 豁免只加在工作树，历史扫描仍把公开 `/users/` 地址报成
    命中。现在两边都走这里（H3 用 grep 粗筛整行再用同一份正则判白名单）。
    """
    out = [
        # 与 H3 的 `git grep -i` 同口径：大小写变体同样是本机痕迹（2026-12-31 审查）
        ("家目录", re.compile(USERS_URL_EXEMPT + re.escape(HOME_DIR), re.IGNORECASE)),
    ]
    if owner:
        # 两侧都要边界，且两种分隔符都吃（2026-12-08 审查）：
        # 左边放宽到行首或 `\ / ~`（反斜杠形态 `C:\Users\<owner>\...` 是本机真语料，
        # 以前整类漏报）；右边用负向前瞻挡住同名前缀（`Users/<owner>x` 不是家目录，却会被
        # 当 BAD 硬挡发布）。
        out.append(("家目录（无前导斜杠）", re.compile(
            USERS_URL_EXEMPT + r"(?:^|[\\/~])Users[\\/]" + re.escape(owner)
            + r"(?![A-Za-z0-9_.-])",
            re.IGNORECASE)))
    return out

# 测试夹具：这些文件里**故意**写着真实格式的假密钥（红act 用例需要），
# 报 INFO 而不是 BAD，免得每次都把同一个假值当成泄漏。
SECRET_FIXTURES = ("internal/redact/", "internal/work/", "docs/环境变量.md", "SECURITY.md")

SECRET_PATTERNS = [
    ("openai/通用 sk-", re.compile(r"\bsk-[A-Za-z0-9_-]{20,}")),
    ("github token", re.compile(r"\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}")),
    ("aws access key", re.compile(r"\bAKIA[0-9A-Z]{16}\b")),
    ("private key block", re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")),
    ("slack token", re.compile(r"\bxox[baprs]-[A-Za-z0-9-]{10,}")),
    ("google api key", re.compile(r"\bAIza[0-9A-Za-z_-]{35}\b")),
]

# ❌ 类：通用形态 —— 家目录、私有工作目录约定、内网地址。
# 这些是"形状"，不含具体名字，写进公开源码没有泄漏面（家目录运行时从 $HOME 推导）。
#
# 私有 Plan 路径只认「带具体子目录/文件名」的形态：裸前缀（`Documents/Plan` 或带一个尾斜杠的
# `Documents/Plan/…`）只是目录约定举例，不含私有信息。2026-12-31：internal/store/adopt.go 的
# 10 个历史版本注释里拿 `读 ~/Documents/Plan/…` 当例子，按裸前缀报会变成永远洗不掉的 ⚠。
# 工作树（第 3 条）与历史（H3）共用本口径；省略号 `…` 表示还没写到具体名字，不算命中。
# 大小写口径必须与历史那把 `git grep -i` 一致（2026-12-31 审查）：以前这里区分大小写，
# 小写形态的真路径被 grep 捞出来却判不成真路径，静默降级进 H3c 的 INFO。
PLAN_REAL_RX = re.compile("Documents/" + "Plan" + r"[\\/][^\s/\\…,，、。；;：)）」』\"'`]",
                          re.IGNORECASE)


def private_markers():
    """❌ 类规则的（名字, 正则）表 —— **运行时构造**，因为家目录形态要现算。

    为什么不能只写 `re.escape(HOME_DIR)`（2026-12-08 审查）：HOME_DIR 带前导斜杠
    （`/Users/<user>`），而真实语料里大量是**相对形态** `Users/<user>`（无前导斜杠，
    cards 里 59 条就是这么存的）。只匹配带斜杠的那条，等于放行一整类痕迹。
    名字取 `repo_owner()`（读 go.mod）：本机与 CI 同一判据，不把用户名写死在源码里。
    """
    owner = repo_owner()
    # 字面量拆开拼：第 3 条不再整文件豁免本脚本（2026-12-09 审查），规则文本本身
    # 不能把自己判红。
    out = home_dir_rules(owner) + [("私有 Plan 路径", PLAN_REAL_RX)]
    return out

# ❌ 类：本机私有词（产品名 / 旧系统名 / 基础设施名）。
#
# 名单**不写进源码**：这份脚本会公开，把私有名当规则写在这里等于自己泄一次。
# 词表落在被忽略的路径，一行一个词（`#` 注释），存在则启用：
#   仓库内 `.mnemo/precheck-private.txt`（与仓库内记忆同目录，已被 .gitignore 忽略）
#   机器级 `~/.config/mnemo/precheck-private.txt`
PRIVATE_WORDS_FILES = [
    os.path.join(".mnemo", "precheck-private.txt"),
    os.path.join(HOME_DIR, ".config", "mnemo", "precheck-private.txt"),
]

# 2026-12-11：历史上 2 个文档版本里出现过 2 个 8 位前缀，当天已用 `git filter-repo --replace-text`
# 洗净并强推两端（记录在 docs/发版检查.md「已处理的历史泄漏」）。本规则仍保留 —— 它防的是下一次。
# H3 出现命中时按同一流程处理：先 `git bundle` 备份，再 filter-repo，再强推，最后在这里确认 H3 为 0。
SESSION_ID = re.compile(r"\b01a[0-9a-f]{5}\b")
# 仓库自己的假值族：`01a000` + 两位（历史那一轮洗出来的）。真会话 id 的 6 位前缀不是它。
SESSION_ID_ALLOW_PREFIX = "01a000"
# 显式假值（`01abcdef` / `01adead0` 这类占位串，肉眼可辨）：单测夹具用它们，
# 这样"夹具不被门禁打红"和"真 id 一定被打红"两件事同时成立。
# `01adead1`/`01adead2` 也是同一族：它们是本脚本自检用过的取样值（现在改成拆开拼，
# 但历史提交里还留着整串），当成显式假值才能让 H3 对旧 blob 不报假警。
SESSION_ID_ALLOW_EXACT = {"01abcdef", "01adead0", "01adead1", "01adead2"}

# 门禁脚本历史版本里的"规则文本自指"（H3 用）：check 3 的正则与自检夹具就是这几个字面量，
# 它们从第一天起就随本文件公开，不构成泄漏。**只放行这几个具体字面量**，不是整文件豁免 ——
# 真 Plan 路径（带子目录的那种）或真私有词粘进来，照样进 WARN（2026-12-09 审查）。
SELF_HIST_LITERALS = (
    "Documents/" + "Plan",              # 规则文本本身（re.compile 里那个前缀）
    "Documents/" + "Plan/22-a/b.md",    # 自检夹具
)

# 自指豁免擦夹具字面量时**只擦独立出现**的那些：紧贴路径字符时它只是更长真路径的一段
# （夹具串后面还接着 `/secret/x.md`，或写成 `…/b.mdx`），以前 `text.replace()` 会把那段
# 真路径一起擦掉、再当成「自指」放过（2026-12-31 审查）。大小写按 `git grep -i` 口径。
SELF_FIXTURE_LIT_RXS = tuple(
    re.compile(r"(?<![A-Za-z0-9_.\-/\\])" + re.escape(lit) + r"(?![A-Za-z0-9_.\-/\\])",
               re.IGNORECASE)
    for lit in SELF_HIST_LITERALS[1:])


def scrub_self_literals(text):
    """把自检夹具字面量从一行里擦掉，只擦**独立出现**的（两侧不紧贴路径字符）。"""
    for rx in SELF_FIXTURE_LIT_RXS:
        text = rx.sub("", text)
    return text


# 本脚本自己必然包含上面那些模式（规则得写出来），扫它只会自指。
SELF_SKIP = {"scripts/precheck-public.py"}

REQUIRED_IGNORES = [
    "bench/golden/*.jsonl",
    # 2026-12-10：规则从精确名扩成通配 —— 精确名只护住 .txt，归档文件
    # （exclude-sessions.archive.txt）与 .bak-* 一建就会被 git 跟踪。
    "bench/golden/exclude-sessions*.txt*",
    "*.db",
    "/bin/",
    "/dist/",
    "/.mnemo/",
]

GOLDEN_ALLOW = {"README.md", "eval-sets.txt", "verify_golden.py"}

# 内容扫描的扩展名白名单 —— **只有一处**。
#
# 2026-12-06：以前第 3/4/5 类各写一份，三份**全都漏了 `.jsonl`**；而仓库内记忆正是
# `.mnemo/memory.jsonl`（产品特性，必须跟代码一起提交）。于是真实会话 id、裸用户名、
# 私有 Plan 路径一路绿灯，转公开的门禁打出"七类全过"。教训：白名单写多份 = 必然漂移，
# 新类型只加这里。
SCAN_EXTS = (
    ".md", ".go", ".sh", ".py", ".yml", ".yaml", ".json", ".jsonl", ".txt", ".ps1",
    ".mod", ".sum", ".sql", ".ts", ".js", ".html", ".tmpl", ".conf", ".ini", ".toml",
)

# 按**文件名**扫（后缀白名单挡不住这些：`.env.local` 的后缀是 `.local`）。
SCAN_NAME_RX = re.compile(
    r"(^|/)(\.env(\..+)?|secrets?\.(yaml|yml|json|txt)|credentials\.(yaml|yml|json))$")


def scannable(path):
    """这个文件要不要做内容扫描（扩展名白名单 或 敏感文件名）。"""
    return path.endswith(SCAN_EXTS) or bool(SCAN_NAME_RX.search(path))


# 跟踪文件卫生：不该入库的文件形态。`.env` 的变体（`.env.local`）以前因为正则要求
# 匹配到行尾而漏掉，`.jsonl` 侧同理（只特判了 feedback.jsonl）。
TRACKED_BAD_RX = re.compile(
    r"(\.db|-wal|-shm|\.env(\..+)?$|auth\.json|(secrets?|credentials)\.(ya?ml|json|txt)$|\.pem$|\.key$)")
# 例外：`feedback.jsonl` 是产品格式。
# 仓库内记忆 `.mnemo/memory.jsonl` **不在例外里** —— 作者自己的那份含个人运营细节，
# 只留本机（见 .gitignore）；特性本身仍支持任意仓库把这份文件入库。
TRACKED_ALLOW = {"feedback.jsonl"}

# 本脚本自己必然包含上面那些模式（规则要写出来），扫它只会自指 → 跳过自身。


def git(*args):
    p = subprocess.run(["git", *args], capture_output=True, text=True)
    if p.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)}: {p.stderr.strip()}")
    return p.stdout


def tracked_files():
    return [f for f in git("ls-files", "-z").split("\0") if f]


def read_text(path):
    try:
        with open(path, "r", encoding="utf-8", errors="ignore") as fh:
            return fh.read()
    except OSError:
        return ""


def module_path():
    """`go.mod` 的 module 行（读不到就空串）。"""
    for ln in read_text("go.mod").splitlines():
        if ln.startswith("module "):
            return ln.split(None, 1)[1].strip()
    return ""


def repo_owner():
    """仓库主人的 GitHub 名，从 module 路径现读（`github.com/<owner>/<repo>`）。

    不写死的原因：这个脚本会随仓库公开，把用户名当常量写在这里就是多一处泄漏。
    """
    parts = module_path().split("/")
    return parts[1] if len(parts) > 2 else ""


def repo_name():
    """仓库名（`<owner>/<repo>` 形状里的 repo 段）。

    取**git remote 的最后一段**，取不到才退回 go.mod 的 module 行（2026-12-08 审查）：
    go.mod 是本仓自己写的，换 fork / 改名后它还是旧名，`gh release download --repo
    <owner>/<新名>` 这种合法安装命令会被 `{owner}/{repo}` 白名单判成 BAD，把发布闸门堵死。
    """
    slug = module_slug()
    if slug:
        return slug.rsplit("/", 1)[-1]
    parts = module_path().split("/")
    return parts[-1] if parts else ""


def module_slug():
    """`<host>/<owner>/<repo>` —— 优先取 git remote origin，取不到退回 go.mod 的 module 行。

    为什么要 remote（2026-12-06 审查）：go.mod 的 module 行是本仓自己写的，remote 才是
    "这份代码真正发布到哪"；两者不一致时，安装命令会指向一个不存在的模块。
    以前这里只比 **owner 前缀**（`startswith("github.com/<owner>/")`），
    `github.com/<owner>/<别的仓库>` 一样能过 —— 换了 fork 或改名就漏。
    """
    try:
        url = git("remote", "get-url", "origin").strip()
    except Exception:
        url = ""
    if url:
        u = url.rstrip("/")
        if u.endswith(".git"):
            u = u[:-4]
        # 先剥 scheme/user@/端口取出 host，再用**精确相等**判 GitHub（2026-12-08 审查：
        # 以前 `"github.com" in u` 会把 `mirror.github.com.example.net/o/r` 认成 GitHub；
        # `parts[-3]` 无点即丢 host，则 `gitee.com/grp/sub/repo` 被判成 `sub/repo`）。
        rest = u.split("://", 1)[1] if "://" in u else u
        if ":" in rest and "/" in rest:  # scp 形态 git@host:owner/repo
            head, tail = rest.split(":", 1)
            rest = head + "/" + tail.lstrip("/")
        parts = [p for p in rest.split("/") if p]
        if len(parts) >= 3:
            host = parts[0].rsplit("@", 1)[-1].split(":", 1)[0].lower()
            # 多级 group 原样保留（gitee/gitlab 都可能有两层），只把 host 提到最前面
            return host + "/" + "/".join(parts[1:])
    parts = module_path().split("/")
    if len(parts) >= 3:
        return "/".join(parts[-3:])
    return ""


def load_private_words():
    """本机私有词表（一行一个，# 注释）：两份文件**合并去重**，不是命中第一份就短路。

    first-wins 的代价（2026-12-06 审查）：仓库内那份写了两三个词、机器级那份写了十几个，
    于是机器级词表被静默丢弃 —— 门禁照样报"0 命中"，等于给自己发绿灯。
    """
    words = []
    for p in PRIVATE_WORDS_FILES:
        for ln in read_text(p).splitlines():
            ln = ln.split("#", 1)[0].strip()
            if ln and ln not in words:
                words.append(ln)
    return words


# HIT_LINES_MAX 3d 明细里最多报几个命中行号（超出用 … 收尾）。
HIT_LINES_MAX = 5


def hit_lines(rx, text, limit=HIT_LINES_MAX):
    """命中私有词的行号（1 起，最多 limit 个）；只给行号，不回显命中词。

    为什么给全部（而不是只给第一处）：一个文件命中两次时，修掉第一处后仍会红，
    而报告里只有第 1 行 —— 复查的人还得把整个文件再搜一遍，行号就白加了。
    """
    out = []
    for i, ln in enumerate(text.splitlines(), 1):
        if rx.search(ln):
            out.append(i)
            if len(out) >= limit:
                break
    return out


def hit_where(rx, text):
    """明细里的「行号」段：`2,7` / `1,2,3,4,5…`。

    行号是**命中行数**（一行里出现两次只算一行）；「×N」是**出现次数**，两者互不推断。
    只有"命中行数 > 报出的行数"才加 … —— 恰好报满不加，否则会暗示还有下一处，复查白搜
    （2026-12-08 审查）。上限与截断判断共用 HIT_LINES_MAX，不会两处漂移。
    """
    allLines = hit_lines(rx, text, limit=1 << 30)
    shown = allLines[:HIT_LINES_MAX]
    return ",".join(str(x) for x in shown) + ("…" if len(allLines) > len(shown) else "")


def private_word_rx(words):
    """私有词 → 一个不区分大小写的正则（词内 -/_/. 变体自然覆盖）。"""
    if not words:
        return None
    return re.compile("(?:" + "|".join(re.escape(w) for w in words) + ")", re.I)


ERE_SPECIAL = set("\\^$.[]|()*+?{}")


def private_word_ere(words):
    r"""私有词 → POSIX ERE 片段（给 `git grep -E` 用）；没有词表时返回空串。

    为什么不能再直接拿 private_word_rx().pattern（2026-12-09 审查）：它是 **Python** 正则，
    开头的 `(?:` 非捕获组 BSD/GNU grep 都不认 —— 实测整条 git grep 以 rc=128 失败、输出为空，
    而代码只读 stdout，于是 H3 报“0 命中”＝**根本没扫**，又一个假绿。
    另外只转义 ERE 元字符，别用 re.escape：它会把 `-` 写成 `\-`，各家 grep 对 `\-` 的行为不一。
    """
    if not words:
        return ""
    return "(" + "|".join(
        "".join("\\" + c if c in ERE_SPECIAL else c for c in w) for w in words) + ")"


class Report:
    def __init__(self):
        self.rows = []

    def add(self, check, status, detail):
        self.rows.append({"check": check, "status": status, "detail": detail})

    def worst(self):
        order = {BAD: 3, WARN: 2, INFO: 1, OK: 0}
        w = OK
        for r in self.rows:
            if order[r["status"]] > order[w]:
                w = r["status"]
        return w

    def print_human(self):
        width = max(len(r["check"]) for r in self.rows) + 2
        for r in self.rows:
            print(f"{ICON[r['status']]} {r['check'].ljust(width)}{r['detail']}")
        w = self.worst()
        print()
        if w == BAD:
            print("结论：**还不能公开**（先清掉上面的 ❌）")
        elif w == WARN:
            print("结论：可以公开，但上面的 ⚠️ 建议先看一眼")
        else:
            print("结论：七类检查全过（真正的最后一步仍是人决定）")


def check_tracked(files, rep):
    bad = [f for f in files if f not in TRACKED_ALLOW and TRACKED_BAD_RX.search(f)]
    rep.add("1. 跟踪文件卫生", BAD if bad else OK,
            f"库里/日志/密钥类文件被跟踪：{bad}" if bad else f"{len(files)} 个跟踪文件，无库/日志/密钥文件")

    golden = [f for f in files if f.startswith("bench/golden/")]
    extra = [f for f in golden if os.path.basename(f) not in GOLDEN_ALLOW]
    rep.add("1b. 真机评测集", BAD if extra else OK,
            f"bench/golden 里混入了不该入库的文件：{extra}" if extra
            else f"bench/golden 只有 {len(golden)} 个白名单文件（{', '.join(GOLDEN_ALLOW)}）")


def check_gitignore(files, rep):
    ignore = read_text(".gitignore")
    missing = [p for p in REQUIRED_IGNORES if p not in ignore]
    rep.add("2. .gitignore 覆盖", BAD if missing else OK,
            f"缺这些忽略规则（下一次 `git add -f` 就会把本机数据带进历史）：{missing}" if missing
            else f"{len(REQUIRED_IGNORES)} 条关键忽略规则都在")


def check_personal(files, rep):
    # 不再整文件跳过 SELF_SKIP（2026-12-09 审查）：同类 fail-open 只修在密钥侧是不够的 ——
    # 真家目录 / 真 Plan 路径被粘进本脚本，以前工作树这把扫描看不见。规则文本里的字面量
    # 已改成拆开拼（见 private_markers），自检夹具同理，所以本脚本现在自己也能过。
    hits = []
    for f in files:
        if not scannable(f):
            continue
        t = read_text(f)
        if not t:
            continue
        for label, rx in private_markers():
            n = len(rx.findall(t))
            if n:
                hits.append(f"{f}（{label} ×{n}）")
    rep.add("3. 个人痕迹/私有目录", BAD if hits else OK,
            "命中：" + "、".join(hits[:8]) + (f" 等 {len(hits)} 个文件" if len(hits) > 8 else "")
            if hits else "家目录 / 私有 Plan 路径：0 命中")

    words = load_private_words()
    rx = private_word_rx(words)
    if rx:
        hits = []
        for f in files:
            # 3d 仍跳过 SELF_SKIP：这条规则的名字本身就可能命中某个私有词（词表在本机，
            # 我们写字面量的“中性样例”也可能进去了）——“规则文本自指”与“真痕迹漏检”是两回事。
            if f in SELF_SKIP or not scannable(f):
                continue
            t = read_text(f)
            n = len(rx.findall(t))
            if n:
                # 带**命中行号**（最多 5 个，超出加 …）：只报"哪个文件"时，复查得把整个
                # 文件再搜一遍（2026-12-08：docs/实测与基线.md 命中一次就挡住整条发布）。
                # 只给行号，**不回显命中词**。
                # ×N 是**出现次数**，前面是**命中行号**（一行出现两次只算一行）。
                hits.append(f"{f}:{hit_where(rx, t)}（×{n}）")
        rep.add("3d. 本机私有词", BAD if hits else OK,
                f"词表 {len(words)} 个词，命中：" + "、".join(hits[:6]) if hits
                else f"本机私有词表（{len(words)} 个词）：0 命中")
    else:
        rep.add("3d. 本机私有词", INFO,
                "未配置私有词表（可选，防私有产品名/旧系统名回归）：" + " 或 ".join(PRIVATE_WORDS_FILES))

    # 裸用户名（2026-12-08 审查：从 INFO 升 BAD）。
    #
    # 为什么必须进退出码：这个名字来自 go.mod，**在 CI 上同样成立** —— 它是唯一一条
    # 与运行机器无关的痕迹规则。以前报 INFO 不进退出码，等于形同虚设。
    # 放行改成**形状判定**（不再是字面串）：模块路径、raw 徽章、homebrew tap 这三类
    # 本身就是"公开仓库地址"，其余出现一律算痕迹。
    owner = repo_owner()
    bare = bare_owner_hits(files, owner) if owner else []
    rep.add("3b. 裸用户名", BAD if bare else OK,
            (f"{len(bare)} 处非公开形状的 `{owner}`（应改成 `Users/<user>` / `<user>`）："
             + "; ".join(bare[:3]) + (" …" if len(bare) > 3 else "")) if bare
            else (f"除公开地址形状外无 `{owner}`" if owner else "读不到 go.mod 的 module 路径"))


def is_public_owner_shape(seg, owner, repo):
    """这段上下文是不是一个"公开地址形状"（而不是本机痕迹）。

    抽成函数只为了 selftest 能直接断言：这条规则以前是内联在 main() 里的，
    于是"Pages 域名被误报"只能靠人肉跑一次全仓库才发现（2026-12-09）。
    """
    return any(p.format(owner=owner, repo=repo) in seg for p in OWNER_PUBLIC_SHAPES)


def bare_owner_hits(files, owner):
    """扫工作树，返回非公开形状的 owner 命中（带上下文）。"""
    bare = []
    for f in files:
        if f in IDENT_ALLOW or not scannable(f):
            continue
        t = read_text(f)
        for m in re.finditer(re.escape(owner), t):
            seg = t[max(0, m.start() - 32):m.end() + 32].replace("\n", " ")
            if is_public_owner_shape(seg, owner, repo_name()):
                continue
            bare.append(f"{f}: …{seg.strip()}…")
    return bare


def real_session_ids(text):
    """文本里的**真**会话 id 前缀（白名单与本仓库假值族已排除）。

    规则只写在这一处：规则本体与自检共用，否则“假值放过”这条永远测不到。
    """
    return {m.group(0) for m in SESSION_ID.finditer(text)
            if not m.group(0).startswith(SESSION_ID_ALLOW_PREFIX)
            and m.group(0) not in SESSION_ID_ALLOW_EXACT}


def check_session_ids(files, rep):
    # 不再整文件跳过 SELF_SKIP（2026-12-09 审查）：密钥那条已经改成「只放行具体占位串」，
    # 会话 id 这条却整文件豁免 —— 真会话 id 被粘进门禁脚本即完全漏检。
    # 自检需要的取样值要么是 SESSION_ID_ALLOW_EXACT 里的显式假值，要么在源码里拆开拼。
    hits = []
    for f in files:
        if not scannable(f):
            continue
        t = read_text(f)
        ids = real_session_ids(t)
        if ids:
            hits.append(f"{f}:{','.join(sorted(ids)[:3])}")
    rep.add("4. 真实会话 id 前缀", BAD if hits else OK,
            "命中：" + "、".join(hits[:6]) if hits else "非白名单会话前缀：0 命中")


def secret_is_fixture(path):
    """这个路径是否属于"红act 用例需要真实格式假值"的白名单（第 5 条与 H2 共用同一份）。"""
    return any(path.startswith(p) or path == p for p in SECRET_FIXTURES)


# 门禁脚本自身必须含"像密钥的"字面量来自检（第 3 条的三条造脏用例）。豁免**只针对这几个
# 占位串**，不是整文件（2026-12-09 审查：整文件豁免等于这个 .py 同时躲开工作树与历史两把
# 密钥扫描 —— 真凭据被顺手写进来就没人拦了）。
#
# **改自检里的假值必须同步这里**：selftest 有一条反向断言（拿本文件正文跑 SECRET_PATTERNS，
# 每个命中串都必须在这份名单里），漏改立刻红 —— 否则第 5 条会把门禁脚本自己判成 BAD，
# CI 红得像是真泄漏。
SELF_FIXTURE_LITERALS = (
    "sk-abcdefghijklmnopqrstuvwxyz0123",  # 现值
    "sk-abcdefghijklmnopqrst",            # 历史版本里被拆行写成两段的那个前缀
    "AKIAABCDEFGHIJKLMNOP",
    "ghp_abcdefghijklmnopqrstuvwxyz",
)


def self_literal_ok(match):
    """这个命中串是不是本脚本自检用的占位值。"""
    return match in SELF_FIXTURE_LITERALS


def check_secrets(files, rep):
    # 不再整文件跳过 SELF_SKIP（2026-12-09 审查）：门禁脚本自身必须含"像密钥"的占位串，
    # 但它同样要受密钥扫描保护 —— 命中串全落在 SELF_FIXTURE_LITERALS 里才豁免。
    bad, fixtures = [], []
    for f in files:
        if not scannable(f):
            continue
        t = read_text(f)
        if not t:
            continue
        for label, rx in SECRET_PATTERNS:
            ms = rx.findall(t)
            if not ms:
                continue
            if secret_is_fixture(f) or (f in SELF_SKIP and all(self_literal_ok(m) for m in ms)):
                fixtures.append(f"{f}（{label}）")
                continue
            bad.append(f"{f}（{label}）")
    rep.add("5. 密钥形态", BAD if bad else OK,
            "命中：" + "、".join(bad[:6]) if bad else "真实形态密钥：0 命中")
    if fixtures:
        rep.add("5b. 测试夹具里的假密钥", INFO,
                f"{len(fixtures)} 处已知假值（红act 用例需要真实格式）：" + "、".join(fixtures[:4]))


def check_legal(files, rep):
    lic = read_text("LICENSE")
    ok_lic = "Apache License" in lic and "Version 2.0" in lic
    rep.add("6. LICENSE", OK if ok_lic else BAD,
            "Apache-2.0" if ok_lic else "LICENSE 缺失或不含 Apache-2.0 正文")
    missing = [f for f in ("CONTRIBUTING.md", "SECURITY.md", "README.md") if f not in files]
    rep.add("6b. 社区文件", BAD if missing else OK,
            f"缺：{missing}" if missing else "CONTRIBUTING / SECURITY / README 都在")
    mod = module_path()
    want = module_slug()  # `github.com/<owner>/<repo>`：完整路径，不是 owner 前缀
    ok_mod = bool(want) and (mod == want or mod.startswith(want + "/"))
    rep.add("6c. 模块路径", OK if ok_mod else WARN,
            (mod or "读不到 go.mod") if ok_mod
            else f"{mod or '读不到 go.mod'}（远端是 {want or '读不到 git remote origin'}）")


def check_eval_leak(rep):
    """本机评测集 → docs/ 的题面泄漏（≥12 字的题面才算，短词是噪声）。"""
    import glob
    qs = set()
    for f in glob.glob("bench/golden/*.jsonl"):
        for line in open(f, encoding="utf-8", errors="ignore"):
            line = line.strip()
            if not line:
                continue
            try:
                d = json.loads(line)
            except Exception:
                continue
            q = (d.get("q") or "").strip()
            # 只把「像人话的题面」当泄漏源：真机集里还有一大批单 token 的针头串
            # （`internal/store`、`MNEMO_VECTOR_TIMEOUT_MS`、`doc roots add`），它们在散文里
            # 自然出现，当泄漏判只会把检查做成噪声（实测 1466 条里混了 20 处这种）。
            if len(q) >= 25 and " " in q and not q.startswith("mnemo "):
                qs.add(q)
    if not qs:
        rep.add("3c. 评测题面泄漏", INFO, "本机没有 bench/golden/*.jsonl（真机集不入库），跳过")
        return
    hits = []
    for root, _, names in os.walk("docs"):
        for n in names:
            if not n.endswith(".md"):
                continue
            p = os.path.join(root, n)
            t = read_text(p)
            k = sum(1 for q in qs if q in t)
            if k:
                hits.append(f"{p}（{k}）")
    rep.add("3c. 评测题面泄漏", BAD if hits else OK,
            f"{len(qs)} 条题面里，docs 命中：" + "、".join(hits[:5]) if hits
            else f"{len(qs)} 条人话题面在 docs/ 里 0 命中")


def repo_private():
    """仓库现在是不是 private（未登录 API：private/不存在 → 404）。"""
    try:
        # 仓库名走 repo_name()（remote 为准）：写死 "mnemo" 的话，换名/fork 后这条 404 →
        # 被当成"还没公开" → 第 7 条从 BAD 降成 WARN，可见性判定就 fail-open 了
        # （而 CI 现在正式靠第 7 条验公开可达性）。
        req = urllib.request.Request(f"https://api.github.com/repos/{repo_owner()}/{repo_name()}",
                                     headers={"User-Agent": "mnemo-precheck"})
        with urllib.request.urlopen(req, timeout=10) as r:
            d = json.loads(r.read().decode("utf-8", "ignore"))
        return bool(d.get("private"))
    except urllib.error.HTTPError as e:
        # 未登录访问 private 仓 / 不存在的仓都返回 404 —— 对这里就是"还没公开"
        return True if e.code == 404 else None
    except Exception:
        return None  # 网络不通/限流：不归因到仓库


def check_install(rep, offline):
    if offline:
        rep.add("7. 安装链", INFO, "--offline：跳过匿名下载检查")
        return
    urls = set()
    readme = read_text("README.md")
    for m in re.finditer(r"https://raw\.githubusercontent\.com/[^\s`|)]+", readme):
        urls.add(m.group(0).rstrip(".,"))
    for f in ("scripts/install.sh", "scripts/install.ps1"):
        t = read_text(f)
        for m in re.finditer(r"https://[^\s\"')]+\b", t):
            u = m.group(0).rstrip(".,\")")
            # 脚本里的 URL 常带 shell 变量（`$Repo`/`${VERSION}`）：那不是可探的地址，
            # 拿去 curl 只会得到一串没意义的 404（本轮真踩到）。
            if "github" in u and "$" not in u and "{" not in u:
                urls.add(u)
    if not urls:
        rep.add("7. 安装链", INFO, "README/install 脚本里没有可直接探的 GitHub URL")
        return
    bad, okc = [], 0
    for u in sorted(urls)[:6]:
        try:
            req = urllib.request.Request(u, method="GET", headers={"User-Agent": "mnemo-precheck"})
            with urllib.request.urlopen(req, timeout=10) as r:
                code = r.status
        except urllib.error.HTTPError as e:
            code = e.code
        except Exception as e:  # 网络问题不该判成"仓库有问题"
            rep.add("7. 安装链", INFO, f"{u} → {type(e).__name__}（网络不可达，跳过）")
            return
        if code == 200:
            okc += 1
        else:
            bad.append(f"{u} → HTTP {code}")
    if not bad:
        rep.add("7. 安装链", OK, f"{okc} 个安装 URL 匿名可下载")
        return
    private = repo_private()
    if private is True:
        # 仓库还没公开时 404 是**预期**，真正的毛病是 README 把它写成"可用"。
        rep.add("7. 安装链", WARN,
                "仓库仍是 private → " + "；".join(bad) + "（README 已改成\"公开后可用\"；切 public 后重跑本章应转 ✅）")
    elif private is False:
        rep.add("7. 安装链", BAD, "仓库已 public 但匿名下载失败：" + "；".join(bad))
    else:
        rep.add("7. 安装链", WARN, "匿名下载失败（无法判定仓库可见性）：" + "；".join(bad))


def check_history(rep):
    big = subprocess.run(
        "git rev-list --objects --all | git cat-file --batch-check='%(objecttype) %(objectsize) %(rest)' "
        "| awk '$1==\"blob\" && $2>500000 {print $2\" \"$3}' | sort -rn | head -5",
        shell=True, capture_output=True, text=True).stdout.strip()
    rep.add("H1. 历史大文件", WARN if big else OK, big or "历史里没有 >500KB 的 blob")
    # H2：历史里的密钥形态。**必须与第 5 条共用 SECRET_FIXTURES**（2026-12-09 审查）：
    # 裸扫会把 internal/redact 里那批"红act 用例需要的真实格式假值"永久报成 WARN，
    # 门禁于是永远不可能全绿，公开后同一批字符串还会触发 GitHub Secret Scanning 告警。
    # 命中全部列出（以前只取第一条，看不出规模），并写明公开后怎么处置。
    # -o 让每行带**命中串**：这样才能对"门禁脚本自身"只豁免那几个占位值，而不是整文件豁免
    # （2026-12-09 审查）。输出形状是 `<rev>:<path>:<match>`（路径里没有冒号，match 是
    # [A-Za-z0-9_-]，所以按第一个冒号剥 rev、最后一个冒号取 match 是安全的）。
    # 按 \n 切记录（grep_records），不能 .stdout.split()：路径含空格时命中会被切碎/归错路径。
    hist = grep_records(subprocess.run(
        "git grep -o -E 'sk-[A-Za-z0-9_-]{20}|ghp_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}' $(git rev-list --all) 2>/dev/null",
        shell=True, capture_output=True, text=True).stdout)
    hist_fixtures, hist_bad = set(), set()
    for path, match in h2_records("\n".join(hist)):
        if secret_is_fixture(path):
            hist_fixtures.add(path)  # 夹具文件整文件豁免（红act 用例要真实格式的假值）
            continue
        if path in SELF_SKIP and self_literal_ok(match):
            hist_fixtures.add(path)  # 门禁脚本只豁免自检占位串
            continue
        hist_bad.add(path)
    hist_fixtures, hist_bad = sorted(hist_fixtures), sorted(hist_bad)
    rep.add("H2. 历史密钥形态", WARN if hist_bad else OK,
            ("命中（非夹具）：" + "、".join(hist_bad) + " → 公开前必须洗历史；若 GitHub 仍报，在仓库设置里 dismiss")
            if hist_bad else "全历史无（非夹具）密钥形态命中")
    if hist_fixtures:
        rep.add("H2b. 历史里的测试夹具假密钥", INFO,
                f"{len(hist_fixtures)} 个文件是已知假值（红act 用例需要真实格式）：" + "、".join(hist_fixtures)
                + " —— 公开后 Secret Scanning 若报警，在仓库设置里 dismiss 这几条，不要改测试"
                + "（scripts/precheck-public.py 只豁免自检用的占位串，别把真凭据写进那里）")

    # H3：历史里的私有词 / 家目录形态 / 真会话 id（2026-12-09 审查）。单列一个函数，
    # 因为它的判定要能被 selftest 注入故障后断言（fail-closed 不能被改回 fail-open）。
    check_history_h3(rep)


def git_run(args):
    """跑一条 git 命令并把输出抓下来（H3 的默认执行器；selftest 会换成假的）。"""
    return subprocess.run(args, capture_output=True, text=True)


def h2_records(out):
    """把 `git grep -o` 的 stdout 解析成 `[(path, match), …]`。

    只按 `\n` 切记录（grep_records），**不能**按空白 split：路径含空格时命中会被
    切碎、归到错路径（2026-12-31 审查：h2-git-grep）。输出形状 `<rev>:<path>:<match>`：
    rev 是 sha（不含冒号），match 是 [A-Za-z0-9_-]，所以按第一个冒号剥 rev、最后一个冒号
    取 match 是安全的。
    """
    recs = []
    for line in grep_records(out):
        if ":" not in line:
            continue
        rest, match = line.rsplit(":", 1)
        path = rest.split(":", 1)[1] if ":" in rest else rest
        recs.append((path, match))
    return recs


def grep_records(out):
    """把 `git grep` 的 stdout 切成记录：**只按 `\\n`**。

    不能用 `str.splitlines()`：它除了 `\\n` 还在 `\\v \\f \\x1c \\x1d \\x1e \\x85 \\u2028 \\u2029`
    上断行，历史里一行正文（或路径）带这些字符时会被拦腰切成两条：前半照旧当整条处理
    （正文被截断、真路径落在截断点之后就搜不到），后半缺字段被静默丢掉 —— 整段命中从 H3
    里消失（2026-12-31 审查：git-grep-splitlines）。
    """
    return out.split("\n")


def plan_grep_records(out):
    """解析 `git grep -n -z` 的输出 → `[(rev, path, 整行正文), …]`。

    **实测格式**（git 2.54 / Apple Git-157；`--null` 只把记录**内部**的分隔符换成 NUL）：
        `<rev>:<path>\\0<行号>\\0<整行正文>\\n`
    记录之间仍靠行尾 `\\n` 分界，**不是** NUL 终止的 —— `split("\\0")` 会把下一条的
    `<rev>:<path>` 粘进上一条正文（审查建议里那个切法按实测走不通）。
    按 `\\n` 切后每条记录恰好两个 NUL；凑不满的是「路径里含换行」被切开的前半，并到下一
    片再切，扫尾凑不满的残片丢掉（不假报）。
    """
    recs, buf = [], ""
    for part in grep_records(out):
        buf = (buf + "\n" + part) if buf else part
        fields = buf.split("\0")
        if len(fields) < 3:
            continue
        buf = ""
        head, _lno, text = fields[0], fields[1], "\0".join(fields[2:])
        rev, _, path = head.partition(":")  # rev 是 sha（不含冒号），path 可以含冒号
        if path:
            recs.append((rev, path, text))
    return recs


def check_history_h3(rep, run=None):
    """H3：扫全历史的私有词 / 家目录形态 / 真会话 id。

    第 3/3d/4 条只看**工作树**：旧版本的词表、注释、实测记录留在旧 blob 里，工作树改干净了
    门禁照样全绿，而仓库一公开那部分就等于已经公开（实测：旧 precheck-public.py 的 8 行
    内置词表 + 十来处注释里的本机词，全在 main 可达历史上）。

    两种结果严格分开：
      - **命中历史** → WARN。洗历史是不可逆动作（force push + 重打 tag），由人拍板；
        判 BAD 等于把发布永久卡死，人只好把 --history 这一步整个去掉。
      - **扫描没跑成** → BAD（fail-closed）。main 只在 worst()==BAD 时退 1，判 WARN 等于
        publish.sh 的 `|| exit 1` 拦不住、print_human 还会写“可以公开” —— 那是 fail-open，
        这一处同一天被改回来过两次，所以 selftest 里有断言钉着。

    run 是 subprocess.run 的替身（selftest 注入故障用），语义与
    `subprocess.run(args, capture_output=True, text=True)` 一致。
    """
    run = run or git_run
    rv = run(["git", "rev-list", "--all"])
    revs = rv.stdout.split()
    # rev-list 本身失败（GIT_DIR 坏了、仓库损坏）也算“没扫成”：否则 revs 为空 → H3 报 0 命中。
    scan_failed = rv.returncode != 0
    hist_hits = {}   # path → {版本}
    self_notes = set()  # 命中只落在门禁脚本自己的规则文本/夹具上（INFO，不算泄漏）
    plan_notes = set()  # 只有裸 Plan 前缀（目录约定举例，不含私有信息；INFO）
    ere, owner = "", ""  # revs 为空时下面不会赋值；结论行要照实写"扫了哪些"

    def note(lines):
        for entry in lines:
            rev, _, path = entry.partition(":")  # `<rev>:<path>`（-l/-o 都是这个头部）
            if not path:
                continue
            hist_hits.setdefault(path, set()).add(rev[:7])

    if revs:
        # 覆盖面必须与第 3/3d 条一致（2026-12-09 审查）：以前 pats 只有私有词与家目录，
        # 私有 Plan 路径不在里面 —— 而它在历史里正好有一批命中（旧版门禁脚本的规则文本），
        # H3 却报「0 命中」，两把扫描的结论当场对不上。
        # 这里只能拼**ERE**：`private_markers()` 返回的是 Python 正则（带 `(?:`），
        # BSD/GNU grep 都不认 —— 所以按形态手拼，字面量照旧拆开拼（本脚本自己要能过第 3 条）。
        pats = []
        ere = private_word_ere(load_private_words())
        if ere:
            pats.append(ere)
        owner = repo_owner()
        if pats:
            # -o 要命中串：这样才能"只放行门禁脚本里那几个自指字面量"，而不是整文件豁免
            # （与密钥侧 H2 同一手法）。输出形状 `<rev>:<path>:<match>`。
            # -c core.quotePath=false：否则非 ASCII 路径会打成 \345\221\275… 读不出来
            r = run(["git", "-c", "core.quotePath=false", "grep", "-o", "-I", "-i", "-E",
                     "|".join(pats), *revs])
            # rc 不在 (0,1) = 扫描没跑起来（正则不合法、git 太老、对象损坏），**不能当无命中**
            scan_failed = scan_failed or r.returncode not in (0, 1)  # 1 = 没有匹配
            for ln in grep_records(r.stdout):
                head, _, match = ln.rpartition(":")
                rev, _, path = head.partition(":")
                if not path:
                    continue
                hist_hits.setdefault(path, set()).add(rev[:7])
        # 家目录形态单独一把（2027-01-01 债务：users-url-h3）：与工作树第 3 条共用
        # home_dir_rules()（带 USERS_URL_EXEMPT 豁免）—— ERE 不支持 lookbehind，两套口径会再漂移。
        # grep 只做粗筛（-i 整行），判白名单用同一份 Python 正则。
        if owner:
            r = run(["git", "-c", "core.quotePath=false", "grep", "-n", "-z", "-I", "-i", "-E",
                     h3_home_ere(owner), *revs])
            scan_failed = scan_failed or r.returncode not in (0, 1)
            rules = home_dir_rules(owner)
            for rev, path, text in plan_grep_records(r.stdout):
                if any(rx.search(text) for _, rx in rules):
                    hist_hits.setdefault(path, set()).add(rev[:7])
        # 私有 Plan 路径单独一把（2026-12-31）：要整行（`-n`，不带 `-o`），因为「裸前缀 vs
        # 带具体子目录」必须看前缀后面那一个字符 —— 合并进 -o 那把时两者命中串都是
        # `Documents/Plan/`，区分不开（adopt.go 的 10 个历史版本因此被报成永远洗不掉的 ⚠）。
        # 裸前缀只是目录约定举例，不含私有信息；带子目录的真路径仍判 WARN。
        r = run(["git", "-c", "core.quotePath=false", "grep", "-n", "-z", "-I", "-i", "-E",
                 "Documents/" + "Plan" + r"[\\/]", *revs])
        scan_failed = scan_failed or r.returncode not in (0, 1)
        for rev, path, text in plan_grep_records(r.stdout):
            if path in SELF_SKIP:
                # 自指只放行具体字面量（裸前缀 + 历史夹具）：把夹具串从行里抠掉后再判，
                # 同行粘着真路径照样进 WARN（以前「含夹具字面量即整行免检」）
                scrubbed = scrub_self_literals(text)
                if PLAN_REAL_RX.search(scrubbed) is None:
                    self_notes.add(path)
                    continue
                text = scrubbed
            if PLAN_REAL_RX.search(text):
                hist_hits.setdefault(path, set()).add(rev[:7])
            else:
                plan_notes.add(path)
        # 会话 id 要**逐条**判白名单（-o 让每行带命中串），不能整文件放过。
        # 不用 SESSION_ID.pattern 直塞：它带 `\b`，而 BSD grep 的 ERE **不认** `\b`
        # （实测 macOS 上整条正则静默零命中）—— 边界改用 git grep 的 `-w`。
        r = run(["git", "-c", "core.quotePath=false", "grep", "-w", "-o", "-I", "-E",
                 "01a[0-9a-f]{5}", *revs])
        # 这一条同样要查 rc（2026-12-09 审查）：只读 stdout 的话，git 报错会安静地变成
        # “真会话 id：0 命中”。
        scan_failed = scan_failed or r.returncode not in (0, 1)
        heads = []
        for ln in grep_records(r.stdout):
            head, _, match = ln.rpartition(":")
            if head and real_session_ids(match):
                heads.append(head)
        # 不 skip_self（2026-12-09 审查）：门禁脚本自己也得过会话 id 这条。
        note(heads)
    hit_paths = set(hist_hits)
    hist_hits = sorted(hist_hits.items(), key=lambda kv: (-len(kv[1]), kv[0]))
    # 跑过哪些形态要照实写（2026-12-09 审查）：词表没注入时（CI 默认态）私有词那部分根本
    # 没扫，却并进同一句「0 命中」= 假绿。与 3d「未配置私有词表」同一口径。
    scanned = []
    if ere:
        scanned.append(f"私有词（{len(load_private_words())} 个）")
    if owner:
        scanned.append("家目录形态")
    scanned.append("私有 Plan 路径")
    scanned.append("真会话 id")
    if scan_failed:
        rep.add("H3. 历史私有词/家目录/会话 id", BAD,
                "扫描没跑起来（git grep 报错）—— 这不是“无命中”，修好 git/正则再发")
    elif hist_hits:
        rep.add("H3. 历史私有词/家目录/会话 id", WARN,
                "命中（工作树干净 ≠ 历史干净，需 filter-repo 洗）："
                + "、".join(f"{p}（{len(r)} 个版本）" for p, r in hist_hits[:6])
                + (f" 等 {len(hist_hits)} 个文件" if len(hist_hits) > 6 else ""))
    else:
        detail = "全历史的 " + " / ".join(scanned) + "：0 命中"
        if not ere:
            detail += "（私有词表未配置 → 词表那部分没扫，与 3d 同口径）"
        rep.add("H3. 历史私有词/家目录/会话 id", OK, detail)
    partial = "（注：本轮扫描没跑全，以上只是已捞到的部分）" if scan_failed else ""
    if self_notes:
        rep.add("H3b. 历史里的门禁脚本自指", INFO,
                f"{len(self_notes)} 个文件（{'、'.join(sorted(self_notes))}）的历史版本里含规则文本/夹具字面量"
                "（规则文本里的私有 Plan 前缀与自检夹具）—— 它们本来就随本文件公开，不算泄漏；"
                "真路径或真私有词贴进本脚本仍会进 H3 的 ⚠" + partial)
    bare_only = sorted(p for p in plan_notes if p not in hit_paths)
    if bare_only:
        rep.add("H3c. 历史里的裸 Plan 前缀", INFO,
                f"{len(bare_only)} 个文件（{'、'.join(bare_only[:6])}）的历史版本里只有裸前缀"
                "（`Documents/Plan` 或带 `…` 的举例，无具体子目录）—— 不含私有信息，不算泄漏；"
                "带子目录的真路径仍进 H3 的 ⚠" + partial)


def selftest():
    """喂夹具，断言"每一条规则真的会报"。不用 git 库，不读工作树。

    为什么必须自检：白名单漏 `.jsonl` 那个 bug 的表现是**全绿**，肉眼永远看不出来；
    只测"干净的不报"等于没测。所以每条规则都配一条"造脏 → 必报"。

    自检对 cwd 有隐式依赖（repo_owner / module_slug 要读 go.mod 与 git remote）：从仓库外
    `python3 <repo>/scripts/precheck-public.py --selftest` 跑会假报 4 项失败（2026-12-09 审查）。
    所以进来先切到仓库根（由 __file__ 上溯两级），切不过去就明确说出来而不是继续假绿/假红。
    """
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    try:
        os.chdir(root)
    except OSError as e:
        print(f"⚠ 切不到仓库根 {root}（{e}）：module owner / 家目录那几条会假报失败", file=sys.stderr)
    bad = []

    def want(name, cond):
        if not cond:
            bad.append(name)
        print(f"{ICON[OK] if cond else ICON[BAD]} {name}")

    # 1. 白名单本身：新类型必须落在 SCAN_EXTS 里，且按文件名也要能识别
    want("SCAN_EXTS 包含 .jsonl / .sql / .ts / .html",
         all(e in SCAN_EXTS for e in (".jsonl", ".sql", ".ts", ".html")))
    want("scannable() 认 .jsonl（仓库内记忆的格式）", scannable(".mnemo/memory.jsonl"))
    want("scannable() 认 .env 变体", scannable("config/.env.local") and scannable(".env"))
    want("scannable() 认 secrets/credentials 的 yaml/json",
         scannable("deploy/secrets.yaml") and scannable("svc/credentials.json"))

    # 2. 跟踪环境卫生：不该入库的四种形态要拦，两个产品格式要放过
    for f in ("x.db", "x.db-wal", "a/.env.production", "s/secrets.yaml", "s/credentials.json", "k/priv.pem"):
        want(f"TRACKED_BAD_RX 拦 {f}", bool(TRACKED_BAD_RX.search(f)))
    for f in sorted(TRACKED_ALLOW):
        want(f"TRACKED_ALLOW 放过 {f}", not TRACKED_BAD_RX.search(f))

    # 3. 三类内容规则各自的“造脏 → 必报”
    # 自检里**不能再出现**真形态的会话 id 字面量（2026-12-09 审查）：第 4 条与 H3 不再
    # 整文件豁免本脚本，留一个真形态字面量就等于“真 id 粘进来也漏检”的那扇门还开着。
    # 所以阳性用例的取样值在源码里拆开拼，白名单假值（SESSION_ID_ALLOW_EXACT）才写整串。
    _sid = "01a" + "dead3"
    dirty = {
        "会话 id": ("prefix " + _sid,
                  lambda t: bool(SESSION_ID.search(t))),
        # 字面量拆开拼：第 3 条不再整文件豁免本脚本，夹具不能把自己判红
        "私有路径": ("see " + HOME_DIR + "/x and " + "Documents/" + "Plan/22-a/b.md",
                  lambda t: any(rx.search(t) for _, rx in private_markers())),
        "密钥形态": ("sk-abcdefghijklmnopqrstuvwxyz0123 AKIAABCDEFGHIJKLMNOP "
                  "ghp_abcdefghijklmnopqrstuvwxyz",
                  lambda t: all(rx.search(t) for _, rx in SECRET_PATTERNS[:3])),
    }
    want("3. 私有路径：裸 Plan 前缀不算命中（只认带具体子目录的真路径）",
         not PLAN_REAL_RX.search("读 ~/Documents/" + "Plan/… 举例")
         and bool(PLAN_REAL_RX.search("读 ~/Documents/" + "Plan/25-Agent工作流/x.md")))
    want("私有词表能报（词只在外部词表，不在源码）",
         bool(private_word_rx(["testsecretprod"]).search("x testsecretprod y")))
    _rx = private_word_rx(["testsecretprod"])
    want("命中行号要报全部（不只第一处）",
         hit_lines(_rx, "x\ntestsecretprod y\nz testsecretprod") == [2, 3])
    want("命中行号超过上限时截断", len(hit_lines(_rx, "\n".join(["testsecretprod"] * 9))) == HIT_LINES_MAX)
    # 恰好报满且没有更多命中 → 不加 …（否则暗示还有第 6 处，复查白搜）
    want("恰好满额不打省略号",
         hit_where(_rx, "\n".join(["testsecretprod"] * HIT_LINES_MAX))
         == ",".join(str(i) for i in range(1, HIT_LINES_MAX + 1)))
    want("超出上限才打省略号",
         hit_where(_rx, "\n".join(["testsecretprod"] * 9)).endswith("…"))
    want("同一行出现两次只算一个行号、也不打省略号",
         hit_where(_rx, "testsecretprod testsecretprod") == "1")
    want("私有词表为空时正则不误报", private_word_rx([]) is None)
    # H3 用 git grep -E 扫历史：词表到 ERE 的转换错一步就是“没扫却报全绿”（2026-12-09 审查）
    want("私有词表为空时 ERE 也为空", private_word_ere([]) == "")
    want("私有词 ERE 不含 Python 的 (?: 非捕获组", "(?:" not in private_word_ere(["pkg-cache"]))
    want("私有词 ERE 不把连字符转义成 \\-", "\\-" not in private_word_ere(["pkg-cache"]))
    want("私有词 ERE 仍转义 ERE 元字符", private_word_ere(["a.b"]) == r"(a\.b)")
    want("私有词 ERE 能组合多个词", private_word_ere(["aa", "bb"]) == "(aa|bb)")
    for name, (text, fn) in dirty.items():
        want(f"{name}：造脏能报", fn(text))
    want("真会话 id 能取出来", real_session_ids("prefix " + _sid + " and 01abcdef") == {_sid})
    want("白名单假值不被报（01abcdef / 01adead0 / 01a000 族）",
         real_session_ids("01abcdef 01adead0 01a000ff") == set())
    # 第 4 条不再整文件豁免本脚本（2026-12-09 审查）：那就得钉住"本脚本自身干净"——
    # 谁再往这里粘一个真形态的 id，这条会立刻红。
    want("本脚本自身不落真形态会话 id（第 4 条不再豁免它）",
         real_session_ids(read_text(os.path.abspath(__file__))) == set())

    # H3 的两个关键语义要钉住（2026-12-09 审查）：fail-closed 这一处被改回 fail-open 过两次，
    # 靠人眼盯着没用。用假执行器模拟"git 报错"，全程不碰真仓库。
    class _CP:  # subprocess.CompletedProcess 的最小形状
        def __init__(self, rc, out=""):
            self.returncode, self.stdout, self.stderr = rc, out, ""

    def _fake_git(rev_rc=0, grep_rc=0, grep_out=""):
        def run(args):
            if "rev-list" in args:
                return _CP(rev_rc, "deadbeef\n" if rev_rc == 0 else "")
            return _CP(grep_rc, grep_out)
        return run

    rep = Report()
    check_history_h3(rep, run=_fake_git(grep_rc=128))
    want("H3：git grep 报错判 BAD（fail-closed，不许改回 WARN）", rep.worst() == BAD)
    rep = Report()
    check_history_h3(rep, run=_fake_git(rev_rc=128))
    want("H3：rev-list 报错也判 BAD（否则 revs 为空就报 0 命中）", rep.worst() == BAD)
    rep = Report()
    # 取样 id 同样拆开拼：本脚本自身不许落真形态 id（下面那条断言就是查这个）
    check_history_h3(rep, run=_fake_git(grep_out="deadbeef:docs/x.md:01a" + "12345\n"))
    want("H3：有命中判 WARN（洗不洗历史由人拍板，不是 BAD）", rep.worst() == WARN)

    # H2：`git grep -o` 记录只按 \n 切（grep_records），不能按空白 split —— 路径含空格
    # 时命中必须归到完整路径，不能截断/归错（2026-12-31 审查：h2-git-grep）。
    _h2m = "sk-" + "A" * 24
    want("H2：路径含空格时命中归对路径（不按空白 split）",
         h2_records("deadbeef:docs/my notes.md:" + _h2m + "\n") == [("docs/my notes.md", _h2m)])

    def _plan(rev, path, text, lno="1"):
        """`git grep -n -z` 的一条记录：`<rev>:<path>\0<行号>\0<整行>` + 行尾 `\n`。

        终止符按实测（git 2.54）：`-z` 只把记录**内部**的分隔符换成 NUL，记录之间仍靠
        `\n` 分界 —— 不是 NUL 终止（见 plan_grep_records）。
        """
        return f"{rev}:{path}\0{lno}\0{text}\n"

    def _fake_plan_git(plan_out):
        """只让私有 Plan 路径那条 grep 出（带 -n -z 整行），其余 grep rc=1（无匹配）。"""
        def run(args):
            if "rev-list" in args:
                return _CP(0, "deadbeef\n")
            if "-n" in args and any("Documents/" + "Plan" in a for a in args):
                return _CP(0, plan_out)
            return _CP(1, "")
        return run

    # 裸 Plan 前缀（只有目录约定，没有子目录/文件名）是路径举例，不判 WARN（2026-12-31：
    # internal/store/adopt.go 10 个历史版本里的注释就是这么写的），单列 H3c 的 INFO
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "internal/store/adopt.go", "读 ~/Documents/" + "Plan/… 举例")))
    want("H3：裸 Plan 前缀举例不判 WARN", rep.worst() not in (WARN, BAD))
    want("H3c：裸前缀单独列一行（可审计）",
         any(r["check"].startswith("H3c") for r in rep.rows))

    # 大小写口径必须与 grep -i 一致（2026-12-31 审查）：小写形态的真路径也得判 WARN，
    # 不能被当成裸前缀降级成 H3c 的 INFO
    want("3. 私有路径：小写形态的真路径也命中",
         bool(PLAN_REAL_RX.search("读 ~/documents/" + "plan/25-Agent工作流/x.md")))
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "docs/x.md", "读 ~/documents/" + "plan/25-Agent工作流/x.md")))
    want("H3：case 变体的真 Plan 路径判 WARN（不降级成 H3c）", rep.worst() == WARN)

    # 路径含冒号时 rev/path 不错位（-z 的 NUL 分隔；以前 split(":", 3) 会把路径截断）
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "docs/a:b.md", "读 ~/Documents/" + "Plan/22-secret/x.md")))
    want("H3：路径含冒号时 rev/path 不错位（-z）",
         any("docs/a:b.md" in r["detail"] for r in rep.rows)
         and not any("deadbeef" in r["detail"] for r in rep.rows))

    # 多记录（≥2 条命中）的归属要正确：`-z` 不是 NUL 终止记录，按 `\0` 切字段或按 `\n`
    # 切记录错位一格，后面的记录就会整段漏报 / 记到别人头上（2026-12-31 审查）
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "docs/a.md", "读 ~/Documents/" + "Plan/22-secret/x.md")
        + _plan("cafebabe", "internal/store/adopt.go", "读 ~/Documents/" + "Plan/… 举例")))
    _h3 = [r for r in rep.rows if r["check"].startswith("H3.")]
    _h3c = [r for r in rep.rows if r["check"].startswith("H3c")]
    want("H3：多记录命中归属正确（第 1 条进 WARN、第 2 条进 H3c）",
         rep.worst() == WARN
         and any("docs/a.md" in r["detail"] for r in _h3)
         and all("adopt.go" not in r["detail"] for r in _h3)
         and any("adopt.go" in r["detail"] for r in _h3c))

    # 正文里的 Unicode 断行符（\v \f \x1c… \u2028）不能被当记录分隔：`str.splitlines()`
    # 会在这些字符上切，把一条记录截成两半 —— 后半缺 NUL 被丢，真路径就整段漏报
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "docs/x.md", "前\u2028读 ~/Documents/" + "Plan/22-secret/x.md")))
    want("H3：正文含 Unicode 断行符时命中不丢（仍判 WARN）", rep.worst() == WARN)

    # 路径含换行（-z 里路径不引用也不转义）时，前半片并到下一片再切，不能当残片丢掉
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "docs/a\nb.md", "读 ~/Documents/" + "Plan/22-secret/x.md")))
    want("H3：路径含换行时记录能拼回（仍判 WARN 且归属正确）",
         rep.worst() == WARN and any("docs/a\nb.md" in r["detail"] for r in rep.rows))

    # 门禁脚本自己的规则文本不算泄漏（否则每次发布都挂着一条 ⚠，人就开始无视它）
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "scripts/precheck-public.py", SELF_HIST_LITERALS[0])))
    # worst() 把 INFO 排在 OK 之上（INFO 要让人看见），所以这里断言的是"不是 WARN/BAD"
    want("H3：门禁脚本自指只报 INFO（不是 WARN/BAD）", rep.worst() == INFO)
    want("H3b：自指要单独列一行（别让它悄悄消失）",
         any(r["check"].startswith("H3b") for r in rep.rows))
    # 但真私有词贴进本脚本仍然要报（只放行具体字面量，不是整文件豁免）
    rep = Report()
    check_history_h3(rep, run=_fake_git(
        grep_out="deadbeef:scripts/precheck-public.py:somerealprivateword\n"))
    want("H3：真私有词贴进门禁脚本仍判 WARN", rep.worst() == WARN)
    # 带子目录的真 Plan 路径不能被当成"规则文本自指"放行（自指只放行具体字面量）
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "scripts/precheck-public.py", "Documents/" + "Plan/22-secret")))
    want("H3：带子目录的真 Plan 路径仍判 WARN（自指只放行那两个具体串）", rep.worst() == WARN)
    # 同行粘着夹具字面量 + 真路径：不能因为含夹具串就整行免检（2026-12-31 审查）
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "scripts/precheck-public.py",
              SELF_HIST_LITERALS[1] + " 和 Documents/" + "Plan/22-secret")))
    want("H3：自指行同行粘真路径仍判 WARN（不整行免检）", rep.worst() == WARN)
    # 夹具字面量独立出现仍算自指（INFO），但前缀重叠的真路径不能被擦除一起吞掉
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "scripts/precheck-public.py", SELF_HIST_LITERALS[1])))
    want("H3：夹具字面量独立出现仍报 INFO（自指豁免不变）", rep.worst() == INFO)
    rep = Report()
    check_history_h3(rep, run=_fake_plan_git(
        _plan("deadbeef", "scripts/precheck-public.py",
              SELF_HIST_LITERALS[1] + "/secret/x.md")))
    want("H3：夹具字面量前缀重叠的真路径仍判 WARN（擦除不吞真路径）", rep.worst() == WARN)

    # 扫描没跑成时 H3 已判 BAD，但 H3c 的裸前缀结论也不能静默消失（2026-12-31 审查）
    def _fake_plan_git_fail(plan_out):
        """私有 Plan 那条能跑出裸前缀，但会话 id 那条 grep 报错 → scan_failed。"""
        def run(args):
            if "rev-list" in args:
                return _CP(0, "deadbeef\n")
            if "-n" in args and any("Documents/" + "Plan" in a for a in args):
                return _CP(0, plan_out)
            return _CP(128, "")
        return run

    rep = Report()
    check_history_h3(rep, run=_fake_plan_git_fail(
        _plan("deadbeef", "internal/store/adopt.go", "读 ~/Documents/" + "Plan/… 举例")))
    want("H3c：扫描失败时裸前缀结论仍列出（不静默缺失）",
         rep.worst() == BAD and any(r["check"].startswith("H3c") for r in rep.rows))

    # 3b 的两条形状必须在自检里钉住（2026-12-08 审查）：白名单一旦被改回字面串或
    # 被顺手放宽，三个月后没人记得为什么。raw 徽章**必须放行**、裸 `Users/<owner>` **必须报**。
    _owner = repo_owner() or "someowner"  # 读不到 module owner 也要跑：这几条规则不能假绿
    want("能读到 module owner（3b 白名单要靠它）", bool(repo_owner()))

    def _allowed(seg):
        return is_public_owner_shape(seg, _owner, repo_name())
    want("3b 放行 raw 徽章（githubusercontent.com/<owner>/）",
         _allowed("https://raw.githubusercontent.com/" + _owner + "/x/main/docs/a.svg"))
    # Pages 站点是公开地址（与 github.com/<owner>/ 同族）：2026-12-09 实测它被误报过 ——
    # 官网链接一写进 README，第 3b 条就红，于是只能把站点地址从门面里删掉。
    want("3b 放行 Pages 站点地址（<owner>.github.io/）",
         _allowed("https://" + _owner + ".github.io/mnemo/") and _allowed(_owner + ".github.io/mnemo"))
    want("3b 放行模块路径 / homebrew tap / scoop bucket / --repo",
         _allowed("module github.com/" + _owner + "/mnemo")
         and _allowed("brew tap " + _owner + "/tap")
         and _allowed("brew install " + _owner + "/" + repo_name() + "/" + repo_name())
         and _allowed("scoop bucket add mnemo https://github.com/" + _owner + "/scoop-" + repo_name())
         and _allowed("gh release download --repo " + _owner + "/" + repo_name()))
    want("3b 必报裸 Users/<owner>（无公开形状）",
         not _allowed("实测库里有 Users/" + _owner + " 这种相对形态"))
    want("家目录规则覆盖无前导斜杠形态（Users/<owner>）",
         any(rx.search("Users/" + _owner + "/x") for _, rx in private_markers()))
    # 与 H3 的 grep -i 同口径（2026-12-31 审查）：小写变体也是本机痕迹
    want("家目录规则覆盖小写变体（users/<owner>）",
         any(rx.search("users/" + _owner + "/x") for _, rx in private_markers()))
    want("家目录规则覆盖 Windows 反斜杠形态（C:\\Users\\<owner>\\x）",
         any(rx.search("C:\\Users\\" + _owner + "\\x") for _, rx in private_markers()))
    want("家目录规则不误报同名前缀（Users/<owner>x）",
         not any(rx.search("Users/" + _owner + "x/y") for _, rx in private_markers()))
    # 公开 REST / 网页地址里的 `/users/<owner>` 不是本机痕迹（IGNORECASE 之后与家目录同形，
    # 出现一次整次发布就判 BAD — 2026-12-31 审查）
    want("家目录规则放行 api.github.com/users/<owner>（公开 REST 地址）",
         not any(rx.search("https://api.github.com/users/" + _owner)
                 for _, rx in private_markers()))
    want("家目录规则放行 github.com/users/<owner>（公开网页地址）",
         not any(rx.search("https://github.com/users/" + _owner + "/repos")
                 for _, rx in private_markers()))
    want("家目录规则不放行恶意串（evilgithub.com/users/<owner> 仍报）",
         any(rx.search("https://evilgithub.com/users/" + _owner + "/x")
             for _, rx in private_markers()))
    want("3. 公开地址豁免不是整类放宽（同文本里的真家目录仍报）",
         any(rx.search("https://api.github.com/users/" + _owner + " and " + HOME_DIR + "/x")
             for _, rx in private_markers()))
    # 豁免不挑单一域名（2027-01-01 债务：users-github-com）：枚举的公开站点（gitee/gitlab…）
    # 的 /users/<owner> 也不误报；未枚举的域名（含 evilgithub.com）仍报。
    want("家目录规则放行 gitee.com/users/<owner>（枚举公开站点，不只 github.com）",
         not any(rx.search("https://gitee.com/users/" + _owner + "/repos")
                 for _, rx in private_markers()))
    want("家目录规则放行 gitlab.com/users/<owner>",
         not any(rx.search("https://gitlab.com/users/" + _owner)
                 for _, rx in private_markers()))
    want("家目录规则不放行未枚举域名（evil.example/users/<owner> 仍报）",
         any(rx.search("https://evil.example/users/" + _owner + "/x")
             for _, rx in private_markers()))
    want("USERS_URL_EXEMPT 由 USERS_URL_HOSTS 枚举生成（不挑单一域名）",
         all(re.escape(h) in USERS_URL_EXEMPT for h in USERS_URL_HOSTS) and len(USERS_URL_HOSTS) >= 3)
    # H3 历史扫描与工作树共用 home_dir_rules（含同一份 users-URL 豁免，2027-01-01 债务）
    def _fake_users_git(users_out):
        """只让家目录形态那条 grep 出（带 -n -z 整行），其余 grep rc=1。"""
        def run(args):
            if "rev-list" in args:
                return _CP(0, "deadbeef\n")
            if "-n" in args and any("Users[" in a for a in args):
                return _CP(0, users_out)
            return _CP(1, "")
        return run

    rep = Report()
    check_history_h3(rep, run=_fake_users_git(
        _plan("deadbeef", "docs/x.md", "见 https://github.com/users/" + _owner)))
    want("H3：公开站点 users-URL 不判 WARN（与工作树同一豁免）", rep.worst() not in (WARN, BAD))
    rep = Report()
    check_history_h3(rep, run=_fake_users_git(
        _plan("deadbeef", "docs/x.md", "实测 /Users/" + _owner + "/x")))
    want("H3：真家目录形态仍判 WARN（豁免不是整类放宽）", rep.worst() == WARN)
    want("H3 家目录粗筛覆盖 HOME_DIR 字面量与 Users/<owner> 两种形态",
         all(re.search(h3_home_ere(_owner), t, re.IGNORECASE)
             for t in ("/Users/" + _owner + "/x", HOME_DIR + "/x")))
    want("module_slug 不为多层 group 丢 host",
         "/" not in module_slug().split("/")[0] and "." in module_slug().split("/")[0])
    want("密钥分流：夹具路径进 INFO、其余进 WARN（第 5 条与 H2 共用）",
         secret_is_fixture("internal/redact/redact_test.go") and not secret_is_fixture("cmd/mnemo/x.go"))
    want("本脚本只豁免自检占位串，不是整文件豁免（真凭据写进来仍会报）",
         self_literal_ok("sk-abcdefghijklmnopqrstuvwxyz0123")
         and self_literal_ok("AKIAABCDEFGHIJKLMNOP")
         # 反例串在运行期拼出来：源码里不留第四、第五个"像密钥"的字面量（否则这条规则
         # 自己就要求更多白名单，越滚越大）
         and not self_literal_ok("sk-" + "realLookingSecretValue0001")
         and not self_literal_ok("AKIA" + "IOSFODNN7EXAMPLE"))
    want("假会话 id 族 01a000xx 与显式假值 01abcdef/01adead0 不报",
         not real_session_ids("01a00005 01a000bd 01abcdef 01adead0"))

    # 4. 白名单只能有一处：各检查里不允许再手写扩展名元组（漏一个就是一次假绿）
    src = read_text(__file__)
    needle = ".ends" + "with(("  # 拆开写，不然这条断言自己会被搜到
    stray = [ln.strip() for ln in src.splitlines() if needle in ln and ".md" in ln]
    want("没有第二份扩展名白名单（应只用 scannable()）", not stray)

    # 5'. 豁免清单与自检字面量的同步（2026-12-09 审查）：本文件正文里被 SECRET_PATTERNS 命中的
    # 每个串都必须是 SELF_FIXTURE_LITERALS 的成员 —— 自检里换了个假值（改长度、加前缀）而忘了
    # 同步常量时，第 5 条会把门禁脚本自己判成 BAD，红得像真泄漏。漂移即红。
    drift = sorted({m for _, rx in SECRET_PATTERNS for m in rx.findall(src) if not self_literal_ok(m)})
    want("自检假值与 SELF_FIXTURE_LITERALS 同步（本文件里的密钥形态命中全在白名单）", not drift)

    print()
    if bad:
        print(f"结论：**自检失败** {len(bad)} 项 —— {bad}")
        return 1
    print("结论：自检全过（每个规则都有一条“造脏必报”的回归）")
    return 0


def main():
    ap = argparse.ArgumentParser(description="mnemo 转公开预检（只读，不改仓库）")
    ap.add_argument("--json", action="store_true", help="输出 JSON")
    ap.add_argument("--history", action="store_true", help="另跑历史扫描 H1/H2/H3（慢；发布前必跑）")
    ap.add_argument("--offline", action="store_true", help="跳过网络检查")
    ap.add_argument("--selftest", action="store_true", help="自检各条规则（不用 git 库，可离线）")
    args = ap.parse_args()

    if args.selftest:
        return selftest()

    if not os.path.isdir(".git"):
        print("请从仓库根目录运行（找不到 .git）", file=sys.stderr)
        return 2
    files = tracked_files()
    rep = Report()
    check_tracked(files, rep)
    check_gitignore(files, rep)
    check_personal(files, rep)
    check_eval_leak(rep)
    check_session_ids(files, rep)
    check_secrets(files, rep)
    check_legal(files, rep)
    check_install(rep, args.offline)
    if args.history:
        check_history(rep)

    if args.json:
        print(json.dumps({"status": rep.worst(), "rows": rep.rows}, ensure_ascii=False, indent=1))
    else:
        rep.print_human()
    return 1 if rep.worst() == BAD else 0


if __name__ == "__main__":
    sys.exit(main())
