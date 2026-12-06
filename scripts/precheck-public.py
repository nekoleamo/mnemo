#!/usr/bin/env python3
"""转公开预检：把「能不能把这个仓库丢到公开」变成一条命令。

为什么要有它（2026-12-06）：转公开的检查清单一直是**文档里的一段一段 shell**（见
`~/Documents/notes/22-记忆系统开源/mnemo-开源转公开清单.md` §三），每次都是手敲/复制，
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

# 允许出现"个人标识"的文件：模块路径与 import 必须是作者的 GitHub 名，
# 依赖清单里也是同一串 —— 除此之外出现 `nekoleamo` 都该被问一句。
IDENT_ALLOW = ("go.mod", "go.sum")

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

# ❌ 类：路径/真实 id/旧系统名 —— 命中就是真泄漏，必须改
PRIVATE_MARKERS = [
    ("家目录", re.compile(r"/Users/dev")),
    ("私有 Plan 路径", re.compile(r"Documents/notes")),
    ("私有项目名", re.compile(r"example-agent")),
    ("旧系统名", re.compile(r"legacyctx", re.I)),
    ("旧系统名", re.compile(r"legacymem", re.I)),
    ("旧系统名", re.compile(r"\blegacycli\b", re.I)),
    ("本机基建", re.compile(r"local/panel")),
    ("本机基建", re.compile(r"agent-sync")),
    ("本机基建", re.compile(r"freeworker")),
    ("本机基建", re.compile(r"api-relay")),
]

# ⚠️ 类：私有产品名。它们只以"词表/夹具"形式出现（`fooproj` 与 `foo-proj` 归一化用例），
# 没带路径与会话 id —— 泄漏面只是一个名字。
# **2026-12-06 决定：保留**（改它们要同步改断言变体，收益只是"少一个产品名"）。
# 所以这一项只报 INFO 提醒，不参与"能不能公开"的判断。
PRODUCT_NAMES = [("私有产品名", re.compile(r"\b(?:fooproj|foo-proj|foo_proj|acme|myapp)\b"))]

SESSION_ID = re.compile(r"\b01a[0-9a-f]{5}\b")
# 仓库自己的假值族：`01a000` + 两位（历史那一轮洗出来的）。真会话 id 的 6 位前缀不是它。
SESSION_ID_ALLOW_PREFIX = "01a000"
# 显式假值（`01abcdef` / `01adead0` 这类占位串，肉眼可辨）：单测夹具用它们，
# 这样"夹具不被门禁打红"和"真 id 一定被打红"两件事同时成立。
SESSION_ID_ALLOW_EXACT = {"01abcdef", "01adead0"}

# 本脚本自己必然包含上面那些模式（规则得写出来），扫它只会自指。
SELF_SKIP = {"scripts/precheck-public.py"}

REQUIRED_IGNORES = [
    "bench/golden/*.jsonl",
    "bench/golden/exclude-sessions.txt",
    "*.db",
    "/bin/",
    "/dist/",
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
# 例外：这两个 .jsonl 是**产品格式**，就该跟着代码走 —— 但它们的内容必须被第 3/4/5 类扫到。
TRACKED_ALLOW = {"feedback.jsonl", ".mnemo/memory.jsonl"}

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
    files = [f for f in files if f not in SELF_SKIP]
    hits = []
    for f in files:
        if not scannable(f):
            continue
        t = read_text(f)
        if not t:
            continue
        for label, rx in PRIVATE_MARKERS:
            n = len(rx.findall(t))
            if n:
                hits.append(f"{f}（{label} ×{n}）")
    rep.add("3. 个人痕迹/私有项目名", BAD if hits else OK,
            "命中：" + "、".join(hits[:8]) + (f" 等 {len(hits)} 个文件" if len(hits) > 8 else "")
            if hits else "家目录 / 私有 Plan 路径 / 私有项目名 / 旧系统名：0 命中")

    names = []
    for f in files:
        if f in IDENT_ALLOW or not scannable(f):
            continue
        t = read_text(f)
        for label, rx in PRODUCT_NAMES:
            n = len(rx.findall(t))
            if n:
                names.append(f"{f}（{label} ×{n}）")
    if names:
        rep.add("3d. 私有产品名（已决定保留）", INFO,
                f"{len(names)} 个文件里只作词表/夹具出现（无路径/无 id）—— 改不改由人定：" + "、".join(names[:5]))

    # 裸 nekoleamo：模块路径与依赖清单放行，其余出现都要问一句
    bare = []
    for f in files:
        if f in IDENT_ALLOW or not scannable(f):
            continue
        t = read_text(f)
        for m in re.finditer(r"nekoleamo", t):
            seg = t[max(0, m.start() - 24):m.end() + 24].replace("\n", " ")
            if "github.com/nekoleamo/mnemo" in seg or "nekoleamo/tap" in seg:
                continue
            bare.append(f"{f}: …{seg.strip()}…")
    rep.add("3b. 裸用户名", INFO if bare else OK,
            (f"{len(bare)} 处非模块路径的 `nekoleamo`（多为 README 徽章/署名，自行判断）："
             + "; ".join(bare[:3]) + (" …" if len(bare) > 3 else "")) if bare
            else "除模块路径外无 `nekoleamo`")


def real_session_ids(text):
    """文本里的**真**会话 id 前缀（白名单与本仓库假值族已排除）。

    规则只写在这一处：规则本体与自检共用，否则“假值放过”这条永远测不到。
    """
    return {m.group(0) for m in SESSION_ID.finditer(text)
            if not m.group(0).startswith(SESSION_ID_ALLOW_PREFIX)
            and m.group(0) not in SESSION_ID_ALLOW_EXACT}


def check_session_ids(files, rep):
    files = [f for f in files if f not in SELF_SKIP]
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


def check_secrets(files, rep):
    files = [f for f in files if f not in SELF_SKIP]
    bad, fixtures = [], []
    for f in files:
        if not scannable(f):
            continue
        t = read_text(f)
        if not t:
            continue
        for label, rx in SECRET_PATTERNS:
            if rx.search(t):
                (fixtures if any(f.startswith(p) or f == p for p in SECRET_FIXTURES) else bad).append(f"{f}（{label}）")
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
    mod = read_text("go.mod").splitlines()[0] if read_text("go.mod") else ""
    rep.add("6c. 模块路径", OK if "github.com/nekoleamo/mnemo" in mod else WARN, mod or "读不到 go.mod")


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
        req = urllib.request.Request("https://api.github.com/repos/nekoleamo/mnemo",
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
    keys = subprocess.run(
        "git grep -lE 'sk-[A-Za-z0-9_-]{20}|ghp_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}' $(git rev-list --all) 2>/dev/null | head -3",
        shell=True, capture_output=True, text=True).stdout.strip()
    rep.add("H2. 历史密钥形态", WARN if keys else OK,
            (keys.splitlines()[0][:120] if keys else "全历史无密钥形态命中"))


def selftest():
    """喂夹具，断言"每一条规则真的会报"。不用 git 库，不读工作树。

    为什么必须自检：白名单漏 `.jsonl` 那个 bug 的表现是**全绿**，肉眼永远看不出来；
    只测"干净的不报"等于没测。所以每条规则都配一条"造脏 → 必报"。
    """
    bad = []

    def want(name, cond):
        if not cond:
            bad.append(name)
        print(f"{ICON[OK] if cond else ICON[BAD]} {name}")

    # 1. 白名单本身：新类型必须落在 SCAN_EXTS 里，且按文件名也要能识别
    want("SCAN_EXTS 包含 .jsonl / .sql / .ts / .html",
         all(e in SCAN_EXTS for e in (".jsonl", ".sql", ".ts", ".html")))
    want("scannable() 认仓库内记忆 .mnemo/memory.jsonl", scannable(".mnemo/memory.jsonl"))
    want("scannable() 认 .env 变体", scannable("config/.env.local") and scannable(".env"))
    want("scannable() 认 secrets/credentials 的 yaml/json",
         scannable("deploy/secrets.yaml") and scannable("svc/credentials.json"))

    # 2. 跟踪环境卫生：不该入库的四种形态要拦，两个产品格式要放过
    for f in ("x.db", "x.db-wal", "a/.env.production", "s/secrets.yaml", "s/credentials.json", "k/priv.pem"):
        want(f"TRACKED_BAD_RX 拦 {f}", bool(TRACKED_BAD_RX.search(f)))
    for f in sorted(TRACKED_ALLOW):
        want(f"TRACKED_ALLOW 放过 {f}", not TRACKED_BAD_RX.search(f))

    # 3. 三类内容规则各自的“造脏 → 必报”
    dirty = {
        "会话 id": ("prefix 01a000j and 01a000i",
                  lambda t: bool(SESSION_ID.search(t))),
        "私有路径": ("see " + "/Users/" + "nekoleamo" + "/x and Documents/notes/22-a/b.md",
                  lambda t: any(rx.search(t) for _, rx in PRIVATE_MARKERS)),
        "密钥形态": ("sk-abcdefghijklmnopqrstuvwxyz0123 AKIAABCDEFGHIJKLMNOP "
                  "ghp_abcdefghijklmnopqrstuvwxyz",
                  lambda t: all(rx.search(t) for _, rx in SECRET_PATTERNS[:3])),
    }
    for name, (text, fn) in dirty.items():
        want(f"{name}：造脏能报", fn(text))
    want("真会话 id 能取出来", real_session_ids("prefix 01a000j and 01a000i") == {"01a000j", "01a000i"})
    want("假会话 id 族 01a000xx 与显式假值 01abcdef/01adead0 不报",
         not real_session_ids("01a00005 01a000bd 01abcdef 01adead0"))

    # 4. 白名单只能有一处：各检查里不允许再手写扩展名元组（漏一个就是一次假绿）
    src = read_text(__file__)
    needle = ".ends" + "with(("  # 拆开写，不然这条断言自己会被搜到
    stray = [ln.strip() for ln in src.splitlines() if needle in ln and ".md" in ln]
    want("没有第二份扩展名白名单（应只用 scannable()）", not stray)

    print()
    if bad:
        print(f"结论：**自检失败** {len(bad)} 项 —— {bad}")
        return 1
    print("结论：自检全过（每个规则都有一条“造脏必报”的回归）")
    return 0


def main():
    ap = argparse.ArgumentParser(description="mnemo 转公开预检（只读，不改仓库）")
    ap.add_argument("--json", action="store_true", help="输出 JSON")
    ap.add_argument("--history", action="store_true", help="另跑历史扫描（慢）")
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
