#!/usr/bin/env python3
"""文档一致性检查：把「文档里写的数」与「代码/产物里真实存在的数」逐项对上。

为什么要这一支（2026-12-09）：doc-30 的成绩在文档里静默过期过一次 —— 表上写着 11/20/26，
库里最新一条是 11/17/25，两边零交集，谁也不知道该信哪个。人肉核对必然再漏一次，
所以把"唯一出处"和"门面"之间的每一条连线变成断言。

检查项（每项都会说明"跳过"还是"通过"，跳过**不算失败**但会打印原因）：

  1. 工具面字节       README/英文页里的 `tools/list` 数字 == 真跑一次 MCP 握手量出来的
  2. 命令数           文档里的"首屏 27 / 第二屏 12" == `mnemo --help` 数出来的
  3. schema / 依赖    "schema v23" == internal/store 的常量；"6 个依赖" == go.mod 直接依赖条数
  4. 产物字节与余量   README 的 arm64/amd64 体积 == dist/ 里那份 tar.gz 的真实大小
                      （无 dist → 跳过；`--artifact-only` 下设「跳过」的情况一律判红）
  5. 延迟必须带负载   出现 p95/ms 的段落里必须有负载口径词，否则读数不可归因
  6. doc-30 == 库     基线页里那组 hit@1/3/8 与 MRR == bench_results 里最新一条 kind='doc'
  7. 镜像 tag 对齐    Gitee 最新 release tag == GitHub 最新 tag（--offline 跳过）
  8. 四渠道命令串一致 curl / iwr / brew / scoop 四条命令在 README、教程、packaging、site 里逐字一致
  9. 评测集不入库    bench/golden 下没有**被 git 跟踪**的 exclude-sessions* / *.jsonl（那些带着真实会话 id）
 10. CHANGELOG 版本段 CHANGELOG 里详细版本段 ≤ 3（更早的折进「历史版本一览」）

用法：
  python3 scripts/check-docs-consistency.py                 # 全跑（有网就查 Gitee）
  python3 scripts/check-docs-consistency.py --offline       # CI 用：不联网
  python3 scripts/check-docs-consistency.py --binary ./bin/mnemo --db ./mnemo.db

发布前（pre-push，由 scripts/publish.sh 自动调用；release.yml 里是二次兜底）：
  python3 scripts/check-docs-consistency.py --offline --artifact-only --dist-dir dist/<tag>
  # 只跑第 4 项；strict —— 目录空 / 缺 darwin 包 / 没有 tar 都算红（跳过等于没把关）
"""
import argparse
import glob
import json
import os
import re
import subprocess
import sys
import urllib.request

OK, INFO, BAD = "✅", "ℹ️", "❌"
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

# 门面文件：这些是"用户第一眼看到的"，也是数字漂移最容易发生的地方。
FACE = ["README.md", "README.en.md", "docs/en/commands.md", "docs/en/README.md"]


def face_files():
    """门面文件 + 官网（site/ 还没落盘时自动为空，不报错）。"""
    site = [os.path.relpath(p, ROOT) for p in glob.glob(os.path.join(ROOT, "site", "**", "*.html"), recursive=True)]
    return FACE + sorted(site)
# 数一数就算数的地方（正文页，允许出现"当时那次实验"的旧读数，但延迟必须带负载口径）。
PROSE = ["docs/实测与基线.md", "docs/架构-档位边界.md", "docs/设计取舍.md"]

BIN_LIMIT = 20 * 1024 * 1024      # 门禁（README 承诺 ≤20 MiB）
BIN_WARN = BIN_LIMIT * 95 // 100  # 95% 预警线

LOAD_WORDS = ("负载", "load", "/核", "核）", "uptime")
# 只认"p50/p95 = 数字 ms"这种读数：`延迟 +61 ms`、`延迟 +0~1 ms` 是增量，不是读数，
# 它们本来就不需要负载口径（增量是同一次测量内部比的）。
# 只认"p50/p95 = 数字 ms"这种读数：`p95 +61 ms` / `p95 40~130 ms` / `p95 ≤51 ms` 分别是增量、
# 预算区间与红线承诺，都不是"某次测量读出来的延迟"，不该要求负载口径。
LATENCY_RX = re.compile(
    r"p(?:50|95)[^A-Za-z\n]{0,12}?(?<![+~≤>→≥])(?<![0-9])\d+\s*(?:/\s*\d+\s*)?ms"          # p50 30 ms
    # 倒序写法（30 ms p50）：`(?<![0-9])` 不可省 —— 否则会在「≥100 ms」里从第二个 0 开始匹配，
    # 于是把「≥100 ms 撞 p95 40~130 ms 的预算」这句预算句误判成一次没写负载的读数。
    r"|(?<![+~≤>→≥])(?<![0-9])\d+\s*(?:/\s*\d+\s*)?ms[^A-Za-z\n]{0,12}?p(?:50|95)")


def read(rel):
    path = os.path.join(ROOT, rel)
    if not os.path.exists(path):
        return None
    with open(path, encoding="utf-8") as f:
        return f.read()


def where(rel, needle):
    """命中行的行号（报错要指行号，否则人还得自己搜）。"""
    text = read(rel) or ""
    for i, line in enumerate(text.split("\n"), 1):
        if needle in line:
            return i
    return 0


class Report:
    def __init__(self):
        self.fail = 0

    def add(self, name, ok, detail, skip=False):
        if skip:
            print(f"{INFO} {name}（跳过）{detail}")
            return
        if not ok:
            self.fail += 1
        print(f"{OK if ok else BAD} {name}  {detail}")


# ---------------------------------------------------------------- 1. 工具面字节

def mcp_tools_bytes(binary):
    """真跑一次 MCP 握手，量四个口径。返回 dict 或 None（拿不到就跳过）。"""
    try:
        p = subprocess.Popen([binary, "mcp"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                             stderr=subprocess.DEVNULL, text=True, bufsize=1, cwd=ROOT)
    except OSError:
        return None
    try:
        req = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize",
             "params": {"protocolVersion": "2025-06-18", "capabilities": {},
                        "clientInfo": {"name": "consistency", "version": "0"}}},
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
        ]
        for r in req:
            p.stdin.write(json.dumps(r) + "\n")
        p.stdin.flush()
        for line in p.stdout:
            o = json.loads(line)
            if o.get("id") == 2:
                res = o["result"]
                # 口径必须写死：compact + 不转义中文 = 人真正发给模型的那份。
                size = lambda x: len(json.dumps(x, separators=(",", ":"), ensure_ascii=False).encode())
                return {"result": size(res), "tools": size(res["tools"]),
                        "tool": size(res["tools"][0]), "response": size(o)}
    finally:
        try:
            p.stdin.close()
        except Exception:
            pass
        p.kill()
    return None


def check_tools_bytes(rep, binary, measured):
    # 文档承诺的是「`result` 载荷 compact」这个口径；其它三个口径只用来解释差异。
    #
    # 2026-12-09 审查（两处）：① 正则只认三位数 —— 工具面涨到 1000 B 以上时文档改写成
    # 「1024 B」就一处也匹配不到，脚本打「无断言」绿灯；② 以前用 `n >= 500` 把别的字节数
    # （二进制体积、快照大小）剔掉，四位数时那个阀值同时放行了错误值。现在按**上下文**判：
    # 只有同一段话里出现「工具面 / tools-list / 载荷 / payload / result」的才算这条 claim。
    CTX_WORDS = ("工具面", "tool surface", "tools/list", "载荷", "payload", "`result`")
    claims = []
    for rel in face_files():
        text = read(rel)
        if text is None:
            continue
        for m in re.finditer(r"\d{3,5} B\b", text):
            ctx = text[max(0, m.start() - 100):m.end() + 100]
            if not any(w in ctx for w in CTX_WORDS):
                continue
            claims.append((rel, int(m.group(0).split()[0]), m.group(0)))
    if not claims:
        # 以前这里 skip 绿灯：正则一失效就永久静默。现在直接红 —— 门面上"没有字节承诺"
        # 本身就是不该发生的（三个数字里就包含它）。
        rep.add("1. 工具面字节", False,
                "门面里找不到「工具面 / tools-list 的 result 载荷」字节数：承诺丢了（或正则失效）")
        return
    if measured is None:
        rep.add("1. 工具面字节", True, f"没有可跑的二进制（{binary}），量不出 tools/list", skip=True)
        return
    bad = [(rel, n, raw) for rel, n, raw in claims if n != measured["result"]]
    detail = (f"文档写 {claims[0][1]} B，实测 result 载荷 compact {measured['result']} B"
              f"（tools {measured['tools']} / 单个 tool {measured['tool']} / 整个响应 {measured['response']}）")
    if bad:
        rel, n, raw = bad[0]
        ln = where(rel, f"**{n} B**") or where(rel, f"{n} B")
        rep.add("1. 工具面字节", False, f"{rel}:{ln} 写 {n} B —— {detail}")
    else:
        rep.add("1. 工具面字节", True, detail)


# ---------------------------------------------------------------- 2. 命令数

def first_screen_commands(binary):
    try:
        out = subprocess.run([binary, "--help"], capture_output=True, text=True, cwd=ROOT).stdout
    except OSError:
        return None
    if "Available Commands:" not in out:
        return None
    head = out.split("Available Commands:", 1)[1].split("Flags:", 1)[0]
    # 口径与文档一致：Available Commands 的**全部**行数（含 cobra 自带的 completion / help）——
    # README 的"首屏 27 条"数的就是这些，少算两条会天天报假红。
    return [l.split()[0] for l in head.strip().split("\n") if l.strip()]


def check_command_count(rep, cmds):
    text = read("README.md") or ""
    m = re.search(r"首屏\s*(\d+)\s*条", text)
    m2 = re.search(r"第二屏\s*(\d+)\s*条", text)
    if not m:
        rep.add("2. 命令数", True, "README 没写命令数（无断言）", skip=True)
        return
    if cmds is None:
        rep.add("2. 命令数", True, "没有可跑的二进制，数不出命令", skip=True)
        return
    want = int(m.group(1))
    ok = want == len(cmds)
    detail = f"README 写首屏 {want} 条，实测 {len(cmds)} 条"
    if m2:
        detail += f"；第二屏文档写 {m2.group(1)} 条（子命令不在 --help 里数，靠 docs/命令参考.md 自查）"
    if not ok:
        detail = f"README.md:{where('README.md', '首屏')} 写 {want} 条，实测 {len(cmds)} 条：" + "、".join(cmds)
    rep.add("2. 命令数", ok, detail)


# ---------------------------------------------------------------- 3. schema / 依赖

def check_schema_and_deps(rep):
    src = read("internal/store/schema.go") or ""
    m = re.search(r"const SchemaVersion = (\d+)", src)
    schema = m.group(1) if m else None
    claims = []
    # 只认"当前是哪一版"的声明：门面文件全文，加上基线页的生成块（"生成于 … · schema vNN"）。
    # 其余地方的 `schema v19` / `v22 快照` 是历史记述，不是断言 —— 把它们也算进来就是天天假红。
    sources = [(rel, read(rel) or "") for rel in FACE]
    base = read("docs/实测与基线.md") or ""
    sources.append(("docs/实测与基线.md", "\n".join(l for l in base.split("\n") if "生成于" in l)))
    for rel, text in sources:
        for mm in re.finditer(r"schema v(\d+)", text):
            claims.append((rel, mm.group(1)))
    if schema is None:
        rep.add("3. schema", True, "读不到 SchemaVersion 常量", skip=True)
    elif not claims:
        rep.add("3. schema", True, "文档里没写 schema 版本（无断言）", skip=True)
    else:
        bad = [(rel, v) for rel, v in claims if v != schema]
        if bad:
            rel, v = bad[0]
            rep.add("3. schema", False, f"{rel}:{where(rel, f'schema v{v}')} 写 v{v}，代码是 v{schema}")
        else:
            rep.add("3. schema", True, f"文档与代码一致：v{schema}")

    gomod = read("go.mod") or ""
    direct = 0
    in_req = False
    for line in gomod.split("\n"):
        s = line.strip()
        if s.startswith("require ("):
            in_req = True
            continue
        if in_req and s == ")":
            in_req = False
            continue
        if in_req and s and not s.startswith("//") and "indirect" not in s:
            direct += 1
    m = re.search(r"依赖\s*\*\*(\d+)\s*个\*\*|(\d+)\s*direct dependenc", read("README.md") or "")
    en = re.search(r"(\d+)\s*direct dependenc", read("README.en.md") or "")
    claim = int(m.group(1) or m.group(2)) if m else (int(en.group(1)) if en else None)
    if claim is None:
        rep.add("3. 依赖数", True, "门面里没写依赖数（无断言）", skip=True)
    else:
        rep.add("3. 依赖数", claim == direct,
                f"文档写 {claim} 个，go.mod 直接依赖 {direct} 个")


# ---------------------------------------------------------------- 4. 产物字节

def latest_dist_version():
    """dist/ 下最新的版本目录（按版本号排序，不是按 mtime —— 重打过旧版会骗人）。"""
    vers = [os.path.basename(d) for d in glob.glob(os.path.join(ROOT, "dist", "*")) if os.path.isdir(d)]
    if not vers:
        return None

    def key(v):
        return [int(x) if x.isdigit() else 0 for x in re.split(r"[^0-9]+", v)]
    return sorted(vers, key=key)[-1]


def artifact_sizes(dist_dir=None):
    """tar.gz 成员大小（不解包，`tar -tvzf` 就够）。

    dist_dir 为空时用 `dist/` 下**版本号最大**的目录（按版本排序，不是 mtime）；
    publish.sh 用 `--dist-dir dist/<tag>` 显式指定本次发布那份 —— 否则 hotfix 的版本号
    比已有 dist 目录小（或本地还留着上几版）时验的是别人，却显示成功
    （2026-12-10 审查 low）。
    """
    out = {}
    if dist_dir:
        base = dist_dir if os.path.isabs(dist_dir) else os.path.join(ROOT, dist_dir)
    else:
        latest = latest_dist_version()
        if not latest:
            return out
        base = os.path.join(ROOT, "dist", latest)
    for tgz in glob.glob(os.path.join(base, "*.tar.gz")):
        try:
            res = subprocess.run(["tar", "-tvzf", tgz], capture_output=True, text=True)
        except OSError:
            return None
        for line in res.stdout.split("\n"):
            name = line.split()[-1] if line.split() else ""
            if not (name.endswith("mnemo") or name.endswith("mnemo.exe")):
                continue
            # BSD tar 与 GNU tar 的列位置不同（owner 是用户名还是 uid/group），
            # 干脆取"最长的那个纯数字字段"——二进制体积 6~8 位，别的字段都是个位数。
            nums = [int(x) for x in re.findall(r"(?<=\s)(\d{5,})(?=\s)", line)]
            if nums:
                ver = os.path.basename(os.path.dirname(tgz))
                out[f"{ver}/{os.path.basename(tgz)}"] = max(nums)
    return out


def check_artifact_bytes(rep, strict=False, dist_dir=None):
    """第 4 项：dist/ 里的 darwin 二进制体积 ↔ README 体积承诺。

    strict（publish.sh 的 pre-push 用 `--artifact-only` 开）：取不到被比较值就判**红**。
    非 strict 时三处都判跳过 —— CI 上的确有“没有 dist/”的情况，那是环境不具备；
    但发布前跑的时候，同一个分支就变成“这次没验体积却绿灯放行”（2026-12-10 审查 medium：
    空目录 / 缺 darwin 包 / 最新目录为空而旧目录有货，三种都曾 rc=0）。
    """

    def skip(msg):
        rep.add("4. 产物字节", not strict, msg + ("（发布前必须真跑：缺产物/缺 darwin 包都算红）" if strict else ""),
                skip=not strict)

    sizes = artifact_sizes(dist_dir)
    if sizes is None:
        skip("没有 tar 命令")
        return
    if not sizes:
        skip(f"没有产物（{dist_dir or 'dist/'} 下没有 *.tar.gz，先跑 scripts/package.sh）")
        return
    # 期望值**从 README 读**，不在脚本里写死常量（2026-12-09 审查）：写死时二进制涨到 18.0，
    # 即使 README 已同步成 18.0，这条仍红且文案写「README 写 17.7」（实测并不读 README）。
    # 口径：README 的「三个数字」那段里，两种写法都要认：
    #   ① `17.7 MiB（darwin/arm64）· 19.1 MiB（darwin/amd64，…）`（逐平台写明）
    #   ② `**17.7 / 19.1 MiB** —— darwin arm64 / amd64`（合写一行）
    # MiB 与平台名之间允许 `**` 与短标签（如「**17.7 MiB** 单二进制（darwin/arm64）」），
    # 但不许夹别的数字 —— 否则会取到隔壁那个平台的数（2026-12-09 审查：旧正则只允空白与
    # 左括号，带闭合星号的写法两个平台都取不到 → 落进"取不到两个平台"直接红）。
    text = read("README.md") or ""
    want = {}
    for key, os_arch in (("darwin_arm64", "darwin/arm64"), ("darwin_amd64", "darwin/amd64")):
        m = re.search(r"(\d+\.\d)\s*MiB[^\n\d]{0,24}?" + re.escape(os_arch), text)
        if m:
            want[key] = m.group(1)
    if len(want) < 2:
        m = re.search(r"(\d+\.\d)\s*/\s*(\d+\.\d)\s*MiB[^\n]{0,60}?arm64\s*/\s*amd64", text)
        if m:
            want = {"darwin_arm64": m.group(1), "darwin_amd64": m.group(2)}
    if len(want) < 2:
        cand = [l.strip() for l in text.splitlines() if "MiB" in l][:3]
        rep.add("4. 产物字节", False,
                "README 里取不到两个平台的体积承诺"
                f"（arm64={want.get('darwin_arm64')} / amd64={want.get('darwin_amd64')}）；"
                "含 MiB 的候选行：" + (" ／ ".join(cand) if cand else "（无）"))
        return
    checks = []
    for name, size in sorted(sizes.items()):
        for key in ("darwin_arm64", "darwin_amd64"):
            if key in name:
                checks.append((want[key], name, size / 1024 / 1024))
    if not checks:
        skip(f"没有 darwin 产物（{dist_dir or 'dist/'}）—— 发布要两个 darwin 包，缺了 brew 那条渠道就断了")
        return
    bad = []
    for want_mib, name, mib in checks:
        if f"{mib:.1f}" != want_mib:
            bad.append(f"{name} 实测 {mib:.1f} MiB，README 写 {want_mib}")
    detail = "；".join(f"{n.split('/')[-1]} {mib:.1f} MiB" for _, n, mib in checks)
    if bad:
        rep.add("4. 产物字节", False, " / ".join(bad))
    else:
        rep.add("4. 产物字节", True, detail)
        # 余量也报出来：amd64 曾只剩 873 KiB 就撞线，这种"快撞了"必须每次打包都看得见
        worst = min(BIN_LIMIT - s for s in sizes.values())
        print(f"{INFO}   距门禁最小余量 {worst // 1024} KiB（预警线 95% = {BIN_WARN // 1024} KiB）")


# ---------------------------------------------------------------- 5. 延迟带负载

def text_lines(rel, text):
    """按行给检查器用：markdown 一行一行看；HTML 先按块拆行（表格一行就是一条 <tr>）。

    2026-12-09 审查：站点的读数在表格里（`<td>召回 p50</td><td>30 ms</td><td>33 ms</td>`），
    以前直接把 HTML 原文按 \\n 切 —— 整张表挤在一行、标签夹在数字之间，`p50 … ms` 永远匹配不上，
    于是站点上手写的延迟读数没有任何断言。按 </tr></p></li></div> 拆行后单词紧邻数字，正则才看得见。
    """
    if not rel.endswith((".html", ".htm")):
        return text.split("\n")
    t = re.sub(r"(?i)</(?:tr|p|li|div|section|h[1-6]|details|summary|table|thead|tbody|ul)\s*>", "\n", text)
    t = re.sub(r"<[^>]+>", " ", t)
    return [ln.strip() for ln in t.split("\n")]


def check_latency_load(rep):
    bad = []
    for rel in PROSE + face_files():
        text = read(rel)
        if text is None:
            continue
        lines = text_lines(rel, text)
        for i, line in enumerate(lines):
            # 命中串里带 +/~/≤/→ 的一律不是"读数"（增量、预算区间、红线承诺），跳过
            hit = False
            for m in LATENCY_RX.finditer(line):
                if not re.search(r"[+~≤≥>→]", m.group(0)):
                    hit = True
            if not hit:
                continue
            # 同一行或后两行里带负载词就算过了（长句常换行写）；带日期标注的历史读数也放过
            window = " ".join(lines[max(0, i - 2):i + 3])
            if any(w in window for w in LOAD_WORDS):
                continue
            if re.search(r"\d{4}-\d{2}-\d{2}|\d{2}-\d{2}\s", window):
                continue
            bad.append(f"{rel}:{i + 1}")
    if bad:
        rep.add("5. 延迟负载口径", False,
                f"{len(bad)} 处延迟读数没写负载口径（读数不可归因）：{', '.join(bad[:6])}")
    else:
        rep.add("5. 延迟负载口径", True, "所有延迟读数都带负载口径或日期标注")


# ---------------------------------------------------------------- 6. doc-30 == 库

DOC30_RX = re.compile(r"hit@1/3/8\s*=\s*\*{0,2}(\d+)/(\d+)/(\d+)\*{0,2}\s*·\s*\n?\s*MRR\s*(\d+\.\d+)")


def check_doc30(rep, db):
    text = read("docs/实测与基线.md") or ""
    m = DOC30_RX.search(text)
    if not m:
        rep.add("6. doc-30 == 库", True, "基线页里没找到 doc-30 那一组数（无断言）", skip=True)
        return
    want = (int(m.group(1)), int(m.group(2)), int(m.group(3)), float(m.group(4)))
    if not db or not os.path.exists(db):
        rep.add("6. doc-30 == 库", True, f"没有库文件（{db}），对不上（CI 上正常）", skip=True)
        return
    try:
        out = subprocess.run(
            ["sqlite3", db, "select hit1,hit3,hit8,mrr,mnemo_version,datetime(created_at/1000,'unixepoch') "
                            "from bench_results where set_path like '%doc-30%' and kind='doc' "
                            "order by created_at desc limit 1"],
            capture_output=True, text=True)
    except OSError:
        rep.add("6. doc-30 == 库", True, "没有 sqlite3 命令", skip=True)
        return
    row = out.stdout.strip()
    if not row:
        # 2026-12-09 起这是**硬断言**：doc-30 已入册（`bench auto --all` 会跑它），
        # 重构过、有库、却一条 doc 成绩都没有，只能是真的漏跑了 —— 以前这里 "跳过"，
        # 于是“账上有地板”这件事可以永久绿着而没人真跑。
        rep.add("6. doc-30 == 库", False,
                "库里没有 doc-30 成绩：`mnemo bench auto --db <活库> --all --tiers base,pro` 后 `bench baseline --write-doc`")
        return
    hit1, hit3, hit8, mrr, ver, at = row.split("|")
    if not ver.strip():
        # 没版本印记的 doc 成绩不可归因，不能当锚点（以前也走跳过）。
        rep.add("6. doc-30 == 库", False,
                f"库里那条 doc 成绩没有版本印记（{at}），不可归因 —— 文档数 {want[0]}/{want[1]}/{want[2]}，"
                f"库内 {hit1}/{hit3}/{hit8}；用当前二进制的 `bench doc --save` 或 `bench auto` 重钉一次")
        return
    got = (int(hit1), int(hit3), int(hit8), round(float(mrr), 2))
    ok = got == (want[0], want[1], want[2], round(want[3], 2))
    rep.add("6. doc-30 == 库", ok,
            f"文档 {want[0]}/{want[1]}/{want[2]} · {want[3]}，库里最新 {got[0]}/{got[1]}/{got[2]} · {got[3]}"
            f"（{ver} @ {at}）")


# ---------------------------------------------------------------- 7. 镜像 tag

def owner_repo():
    mod = re.search(r"^module\s+(\S+)", read("go.mod") or "", re.M)
    if not mod:
        return None, None
    parts = mod.group(1).split("/")
    if len(parts) < 3:
        return None, None
    return parts[-2], parts[-1]


def check_mirror_tag(rep, offline):
    if offline:
        rep.add("7. 镜像 tag", True, "--offline：不联网，跳过 Gitee/GitHub 比对", skip=True)
        return
    owner, repo = owner_repo()
    if not owner:
        rep.add("7. 镜像 tag", True, "读不到 module 路径", skip=True)
        return

    def fetch(url):
        # 用 curl 而不是 urllib：Gitee 的 API 对 urllib 的请求回 403（2026-12-09 实测），
        # 而 curl 200。这条检查在 CI 里是 --offline 跳过的，只有本机手工跑才联网。
        out = subprocess.run(["curl", "-fsS", "--max-time", "10", "-A", "mnemo-consistency", url],
                             capture_output=True, text=True)
        if out.returncode != 0:
            raise RuntimeError(out.stderr.strip().split("\n")[0][:80] or "curl 失败")
        return json.loads(out.stdout)

    try:
        gh = fetch(f"https://api.github.com/repos/{owner}/{repo}/releases/latest").get("tag_name", "")
    except Exception as e:  # noqa: BLE001 — 网络问题不是文档问题
        rep.add("7. 镜像 tag", True, f"查不到 GitHub 最新 release（{e}）", skip=True)
        return
    # Gitee 侧的账号与 GitHub **不是同一个**（mnemo 在 Gitee 上是另一个账号），
    # 所以不能拿 go.mod 的 owner 去拼 —— 那会 404，然后被当成"跳过"（假绿）。
    # 口径与 scripts/mirror-gitee.sh 一致：MNEMO_GITEE_REPO，缺省下面这个。
    gitee_slug = os.environ.get("MNEMO_GITEE_REPO", "null_593_5354/mnemo")
    gitee_user, gitee_repo = gitee_slug.split("/", 1)
    try:
        gt = fetch(f"https://gitee.com/api/v5/repos/{gitee_user}/{gitee_repo}/releases/latest").get("tag_name", "")
    except Exception as e:  # noqa: BLE001
        rep.add("7. 镜像 tag", True, f"查不到 Gitee 最新 release（{e}）", skip=True)
        return
    rep.add("7. 镜像 tag", gh == gt, f"GitHub {gh or '(无)'} · Gitee {gt or '(无)'}")


# ---------------------------------------------------------------- 8. 四渠道命令串

# 四条渠道 + 镜像变体：每个渠道**只允许这两种写法**（事实源 GitHub / 镜像 Gitee 各一种）。
# 出现第三种就是漂移 —— 用户照着文档敲会发现两条命令行为不一样，而没人知道哪条是新的。
CHANNELS = {
    # 捕获组里排除反引号与行内其他字符：文档里这些命令都是被反引号包着写的，
    # `\S+` 会把收尾的反引号一起吃掉，那就会把"同一个命令"判成两种写法。
    # 捕获组要同时排除反引号与 HTML 边界（引号 / 尖括号 / &）：站点的命令写在
    # `data-copy="…"` 与 `<code>…</code>` 里，不排除就会把收尾的 `">复制</button>` 当命令的一部分。
    "curl": re.compile(r"curl -fsSL (https://[^\s`\"<>&]+/scripts/install\.sh)"),
    "iwr": re.compile(r"iwr -useb (https://[^\s`\"<>&]+/scripts/install\.ps1)"),
    "brew": re.compile(r"(brew install [^\s`\"<>&]+mnemo[^\s`\"<>&]*)"),
    "scoop": re.compile(r"(scoop bucket add mnemo https://[^\s`\"<>&]+)"),
}
CANON = {
    "curl": {
        "https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.sh",
        "https://gitee.com/null_593_5354/mnemo/raw/main/scripts/install.sh",
    },
    "iwr": {
        "https://raw.githubusercontent.com/nekoleamo/mnemo/main/scripts/install.ps1",
        "https://gitee.com/null_593_5354/mnemo/raw/main/scripts/install.ps1",
    },
    "brew": {
        "brew install nekoleamo/mnemo/mnemo",              # 事实源（默认）
        "brew install null_593_5354/mnemo/mnemo",          # Gitee tap（tap 名由 URL 推导，不能自定义）
    },
    "scoop": {
        "scoop bucket add mnemo https://github.com/nekoleamo/scoop-mnemo",
        "scoop bucket add mnemo https://gitee.com/null_593_5354/scoop-mnemo",
    },
}


def check_channels(rep):
    files = [f for f in ("README.md", "README.en.md", "docs/教程.md", "packaging/README.md") if read(f)]
    files += [os.path.relpath(p, ROOT) for p in glob.glob(os.path.join(ROOT, "site", "**", "*.html"), recursive=True)]
    seen = {}
    for rel in files:
        text = read(rel) or ""
        for name, rx in CHANNELS.items():
            for m in rx.finditer(text):
                seen.setdefault(name, {}).setdefault(m.group(1), []).append(rel)
    if not seen:
        rep.add("8. 渠道命令串", True, "没有任何渠道命令（无断言）", skip=True)
        return
    bad = []
    for name, variants in seen.items():
        for v in variants:
            if v not in CANON[name]:
                bad.append(f"{name} 出现未经认可的写法 {v!r}（{where(variants[v][0], v)} 行附近，"
                           f"{', '.join(sorted(set(variants[v])))}）")
    if bad:
        rep.add("8. 渠道命令串", False, "；".join(bad))
    else:
        rep.add("8. 渠道命令串", True,
                "、".join(f"{n}×{len(v)}" for n, v in seen.items()) + "（都在 GitHub / Gitee 两种认可写法内）")



def check_golden_untracked(rep):
    """9. bench/golden 里的评测集与排除表不得入库。

    2026-12-10：`.gitignore` 只写了精确名 `bench/golden/exclude-sessions.txt`，
    实测 `git check-ignore bench/golden/exclude-sessions.archive.txt` 返回 1 —— 归档
    文件一建就会被跟踪，把真实会话 id 提交进公开仓（2026-11-28 清洗移出的正是它）。
    规则已扩成 `exclude-sessions*.txt*`；这条断言防的是"下次有人手滑 add"。
    """
    try:
        out = subprocess.run(["git", "-C", ROOT, "ls-files", "bench/golden/"],
                             capture_output=True, text=True, timeout=20)
    except (OSError, subprocess.SubprocessError) as e:
        rep.add("9. 评测集不入库", True, f"跳过（git 不可用：{e}）", skip=True)
        return
    if out.returncode != 0:
        rep.add("9. 评测集不入库", True, "跳过（不是 git 仓库）", skip=True)
        return
    bad = [ln for ln in out.stdout.splitlines()
           if ln.strip() and ("exclude-sessions" in ln or ln.endswith(".jsonl"))]
    if bad:
        rep.add("9. 评测集不入库", False,
                "bench/golden 里有被跟踪的评测集/排除表（含真实会话 id、不入库）：" + "、".join(bad) +
                " → `git rm --cached` 后确认 .gitignore 规则")
    else:
        rep.add("9. 评测集不入库", True, "bench/golden 下没有跟踪 exclude-sessions* / *.jsonl")


def check_changelog_versions(rep):
    """10. CHANGELOG 的详细版本段 ≤ 3（更早的折进「历史版本一览」）。

    2026-12-11 审查：文件头写着「只留最近三版」，实际并列了四版（v0.5.9/0.5.8/0.5.7/0.5.6），
    而且 v0.5.9 之后 5 个提交一度连「未发布」段都没有 —— 发布物缺口靠人眼发现。
    这里只钉"段数"，内容归 author。
    """
    text = read("CHANGELOG.md")
    if not text:
        rep.add("10. CHANGELOG 版本段", False, "读不到 CHANGELOG.md")
        return
    vers = re.findall(r"^## (v\d+\.\d+\.\d+)", text, re.M)
    has_unreleased = bool(re.search(r"^## 未发布", text, re.M))
    if len(vers) > 3:
        rep.add("10. CHANGELOG 版本段", False,
                f"详细版本段有 {len(vers)} 个（{', '.join(vers)}），文件头的承诺是「只留最近三版」"
                " → 把更早的那版折进「历史版本一览」")
        return
    if has_unreleased:
        # 有「未发布」段就必须有内容：空标题等于下一个人以为已经有地方记了。
        body = text.split("## 未发布", 1)[1].split("\n## ", 1)[0]
        if not body.strip():
            rep.add("10. CHANGELOG 版本段", False, "「## 未发布」是空的：要么写内容，要么删掉这段")
            return
        rep.add("10. CHANGELOG 版本段", True,
                f"{len(vers)} 段（{'、'.join(vers)}）+ 未发布段")
        return
    # 刚发完版的那一刻没有「未发布」段是正常的（publish.sh 反而要求它已被转成版本段），
    # 所以这里**只提示不判红** —— 判红会让"发版提交"本身过不去。
    rep.add("10. CHANGELOG 版本段", True,
            f"{len(vers)} 段（{'、'.join(vers)}）；当前没有「未发布」段（刚发完版或还没开新周期）", skip=True)


# ---------------------------------------------------------------- 发布态标记

def release_ready(tag):
    """`--release-ready <tag>`：publish.sh 在 tag 前调的**唯一**发布态判据。

    为什么单独一条命令（2026-12-11 审查 low）：同一件事以前有三份实现 —— publish.sh 里两条
    grep（notes 整文件匹配、CHANGELOG 行尾锚定）、这里第 10 项的宽松 substring，宽严不一：
    松的那份会放行（`## 未发布（v0.5.11）` 漏拦），紧的那份会假阳（正文里出现「未发布」四字
    就挡）。现在只有这一处：
      · 说明文件看**首个标题行**（release.yml 是 `gh release create --notes-file`，只有标题会
        成为正文首行；正文里提到「未发布」字样是正常的）；
      · CHANGELOG 看**段名**（`^## 未发布`，不锚行尾 —— `## 未发布（v0.5.11）` 也算，别留漏网）。
    返回 0/1 给 publish.sh 直接用。
    """
    rep = Report()
    rel = f"docs/releases/{tag}.md"
    notes = read(rel)
    if not notes:
        print(f"{BAD} 发布态 · 说明文件  找不到 {rel}")
        return 1
    head = ""
    for line in notes.splitlines():
        if line.strip().startswith("#"):
            head = line.strip()
            break
    rep.add("发布态 · 说明标题", "未发布" not in head,
            f"{head or '（无标题）'}" if "未发布" not in head
            else f"{rel} 的首个标题里还有「未发布」：{head} —— 它会原样成为 release 正文，先改成「# mnemo {tag}」")
    ch = read("CHANGELOG.md") or ""
    m = re.search(r"^##[ \t]+未发布", ch, re.M)
    rep.add("发布态 · CHANGELOG", m is None,
            "没有「## 未发布」段" if m is None
            else f"仍有「## 未发布」段：发版前要把它转成「## {tag} · 日期」")
    return 0 if rep.fail == 0 else 1


# ---------------------------------------------------------------- main

def main():
    ap = argparse.ArgumentParser(description="文档一致性检查（数字与代码/产物/库逐个对账）")
    ap.add_argument("--offline", action="store_true", help="不联网（CI 用）：跳过镜像 tag 比对")
    ap.add_argument("--release-ready", metavar="TAG", default=None,
                    help="只验发布态标记（publish.sh 在 tag 前调）：说明标题不含「未发布」、CHANGELOG 没有「## 未发布」段")
    ap.add_argument("--artifact-only", action="store_true",
                    help="只跑第 4 项（产物体积 ↔ README）—— 发布前 pre-push 用，此时没有二进制与活库；取不到被比较值即红")
    ap.add_argument("--dist-dir", default="",
                    help="指定产物目录（如 dist/v0.5.8）；缺省用 dist/ 下版本号最大的那个")
    ap.add_argument("--binary", default="", help="mnemo 可执行文件（默认依次试 bin/mnemo、mnemo、$PATH）")
    ap.add_argument("--db", default=os.path.join(ROOT, "mnemo.db"), help="活库路径（对 doc-30 用）")
    a = ap.parse_args()

    binary = a.binary
    if a.artifact_only:
        binary = ""  # 只验产物体积，不需要跑二进制
    elif not binary:
        for cand in (os.path.join(ROOT, "bin", "mnemo"), os.path.join(ROOT, "mnemo")):
            if os.path.exists(cand) and os.access(cand, os.X_OK):
                binary = cand
                break
        else:
            binary = "mnemo"
    if binary and not os.path.isabs(binary) and os.sep not in binary:
        from shutil import which
        binary = which(binary) or binary

    if a.release_ready:
        return release_ready(a.release_ready)

    rep = Report()
    if a.artifact_only:
        # 第 4 项是唯一不需要二进制/活库的断言，也是唯一一个"红了就得烧一个新版本号"的项。
        # strict：取不到被比较值（空目录 / 缺 darwin 包 / 没有 tar）一律判红而不是跳过。
        check_artifact_bytes(rep, strict=True, dist_dir=a.dist_dir)
        if rep.fail:
            print("\n结论：产物体积没验成或与 README 不一致 —— 发布前这一步不允许跳过")
            return 1
        return 0
    measured = mcp_tools_bytes(binary)
    check_tools_bytes(rep, binary, measured)
    check_command_count(rep, first_screen_commands(binary))
    check_schema_and_deps(rep)
    check_artifact_bytes(rep, dist_dir=a.dist_dir)
    check_latency_load(rep)
    check_doc30(rep, a.db)
    check_mirror_tag(rep, a.offline)
    check_channels(rep)
    check_golden_untracked(rep)
    check_changelog_versions(rep)

    if rep.fail:
        print(f"\n结论：{rep.fail} 项不一致 —— 先改文档或先改代码，别让两套数并存")
        return 1
    print("\n结论：文档与代码/产物/库一致（跳过的项已在上面写明原因）")
    return 0


if __name__ == "__main__":
    sys.exit(main())