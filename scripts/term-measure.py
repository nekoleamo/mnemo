#!/usr/bin/env python3
"""F10 第一步：量「term 抽取率 × 体积 × needles 覆盖」三个数。

不改代码、不建正式表、不调模型。产出三个数，用来决定 event_terms 这条路值不值得写：

  ① 抽取量：每个事件能抽出多少个结构化 term（路径 / 标识符 / 错误码 / 命令行首 token）
  ② 体积：把这些 (event_id, term) 落进一张独立 SQLite 表有多大（对比 events_trgm 的 320 MB）
  ③ 覆盖：needles-950 的 path / cmd / error / title 四类查询，**只用 term 查表**能不能把
     正确答案捞进候选；以及有多少题是「trgm 能命中、term 抽不出来」的（那部分是真损失）

用法：
  python3 scripts/term-measure.py --db ./mnemo.db --needles bench/golden/needles-950.jsonl
  python3 scripts/term-measure.py --db ./mnemo.db --limit 20000     # 抽样快速看体积
"""

import argparse
import json
import os
import re
import sqlite3
import sys
import time

# ---- term 类型（一条规则 = 一类零模型可抽的结构） ----
RE_PATH = re.compile(r"(?:[a-z]:)?(?:[\w.@+-]+/)+[\w.@+-]+\.[a-z0-9]{1,8}")
RE_DIRPATH = re.compile(r"(?:[a-z]:)?(?:[\w.@+-]+/){2,}[\w.@+-]+")
RE_IDENT = re.compile(r"\b[a-z_][a-z0-9_]{11,}\b")
RE_SNAKE = re.compile(r"\b[a-z][a-z0-9]*_[a-z0-9_]{3,}\b")
RE_CODE = re.compile(r"\b(?:e[a-z]{3,}|errno|e[a-z]*_\w+|0x[0-9a-f]{4,}|[a-z]+[0-9]{3,})\b")
RE_TOKEN = re.compile(r"[a-z0-9_][a-z0-9_.-]{1,}")

CAP_PER_EVENT = 24          # 每个事件最多留多少 term（防一条巨量日志撑爆体积）
CMD_TOOLS = {"bash", "sh", "shell", "exec", "terminal", "powershell", "pwsh", "zsh", "run"}


def extract(text, path_col="", kind="", tool=""):
    """从一个事件的 text_norm 抽 term（返回去重后的列表，最多 CAP_PER_EVENT 个）。"""
    out = []
    seen = set()

    def add(t, tag):
        t = t.strip().lower()
        if len(t) < 2 or t in seen:
            return
        seen.add(t)
        out.append((t, tag))

    if text:
        for m in RE_PATH.finditer(text):
            p = m.group(0).strip("/")
            add(p, "path")
            base = p.rsplit("/", 1)[-1]
            add(base, "basename")
            body = p.rsplit(".", 1)[0]
            if body != p:
                add(body, "pathext")
        for m in RE_DIRPATH.finditer(text):
            add(m.group(0).strip("/"), "dirpath")
        for m in RE_IDENT.finditer(text):
            add(m.group(0), "ident")
        for m in RE_SNAKE.finditer(text):
            add(m.group(0), "snake")
        for m in RE_CODE.finditer(text):
            add(m.group(0), "code")
        # 命令行首 token：只对工具调用类事件做（正文里的首词没有信息）
        if kind == "tool_call" or tool.lower() in CMD_TOOLS:
            cmd = first_command(text)
            for tok in cmd[:2]:
                add(tok, "cmd")
    if path_col:
        for m in RE_PATH.finditer(path_col.lower()):
            p = m.group(0).strip("/")
            add(p, "path")
            add(p.rsplit("/", 1)[-1], "basename")
    return out[:CAP_PER_EVENT]


def first_command(text):
    """从工具入参里取命令行前两个 token（JSON 里的 command/cmd，或裸文本首行）。"""
    s = text.strip()
    if s.startswith("{"):
        try:
            obj = json.loads(s)
        except Exception:
            obj = None
        if isinstance(obj, dict):
            for k in ("command", "cmd", "script", "commandline", "argv"):
                v = obj.get(k)
                if isinstance(v, list) and v:
                    return [str(x) for x in v[:2]]
                if isinstance(v, str) and v.strip():
                    s = v
                    break
    line = s.split("\n", 1)[0]
    toks = RE_TOKEN.findall(line.lower())
    return toks[:2]


def q_terms(q):
    """查询侧抽 term（与事件侧同一套规则，外加"整条查询本身"和它的 basename）。"""
    norm = " ".join(q.lower().split())
    terms = [t for t, _ in extract(norm)]
    whole = norm.strip().strip("/")
    if 2 <= len(whole) <= 200:
        terms.append(whole)
        terms.append(whole.rsplit("/", 1)[-1])
    seen, out = set(), []
    for t in terms:
        if t not in seen:
            seen.add(t)
            out.append(t)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", default="mnemo.db")
    ap.add_argument("--needles", default="bench/golden/needles-950.jsonl")
    ap.add_argument("--terms-db", default="/tmp/mnemo-event-terms.db")
    ap.add_argument("--limit", type=int, default=0, help="只扫前 N 个事件（抽样看体积）")
    ap.add_argument("--df-max", type=int, default=50,
                    help="查询侧 term 的文档频率上限（超过就当通用词丢掉；0 = 不过滤）")
    args = ap.parse_args()

    if os.path.exists(args.terms_db):
        os.remove(args.terms_db)
    src = sqlite3.connect(args.db)
    src.execute("PRAGMA query_only=1")
    dst = sqlite3.connect(args.terms_db)
    dst.execute("PRAGMA journal_mode=OFF")
    dst.execute("PRAGMA synchronous=OFF")
    dst.execute("CREATE TABLE event_terms(event_id INTEGER, term TEXT)")
    dst.execute("CREATE TABLE meta(k TEXT, v TEXT)")

    q = "SELECT id, session_id, text_norm, COALESCE(path,''), COALESCE(kind,''), COALESCE(tool_name,'') FROM events"
    if args.limit:
        q += " LIMIT %d" % args.limit
    t0 = time.time()
    ev2sess = {}
    counts = []
    total_terms = 0
    term_len = 0
    by_tag = {}
    rows = []
    n = 0
    for eid, sid, text, path, kind, tool in src.execute(q):
        n += 1
        ts = extract(text or "", path, kind, tool)
        ev2sess[eid] = sid
        counts.append(len(ts))
        for t, tag in ts:
            rows.append((eid, t))
            total_terms += 1
            term_len += len(t)
            by_tag[tag] = by_tag.get(tag, 0) + 1
        if len(rows) >= 50000:
            dst.executemany("INSERT INTO event_terms VALUES(?,?)", rows)
            rows.clear()
    if rows:
        dst.executemany("INSERT INTO event_terms VALUES(?,?)", rows)
    dst.commit()

    counts.sort()
    pct = lambda p: counts[min(len(counts) - 1, int(len(counts) * p))] if counts else 0
    with_terms = sum(1 for c in counts if c > 0)
    print("== ① 抽取量")
    print(f"事件 {n} · 有 term 的 {with_terms}（{with_terms/max(1,n):.1%}）· term 总行数 {total_terms}")
    print(f"每事件 term 数：平均 {total_terms/max(1,n):.2f} · p50 {pct(0.5)} · p95 {pct(0.95)} · p99 {pct(0.99)} · max {counts[-1] if counts else 0}")
    print(f"term 平均长度 {term_len/max(1,total_terms):.1f} 字符")
    print("按类型：" + " · ".join(f"{k} {v}" for k, v in sorted(by_tag.items(), key=lambda kv: -kv[1])))
    print(f"扫描耗时 {time.time()-t0:.1f}s")

    # 体积：加索引后 VACUUM，看文件大小
    t1 = time.time()
    dst.execute("CREATE INDEX ix_event_terms_term ON event_terms(term)")
    dst.execute("CREATE INDEX ix_event_terms_ev ON event_terms(event_id)")
    dst.execute("INSERT INTO meta VALUES('rows', ?)", (str(total_terms),))
    dst.commit()
    dst.execute("VACUUM")
    dst.commit()
    size = os.path.getsize(args.terms_db)
    print("\n== ② 体积")
    print(f"event_terms + 两个索引（VACUUM 后）= {size/1024/1024:.1f} MB"
          f" · 每行约 {size/max(1,total_terms):.0f} 字节 · 建表耗时 {time.time()-t1:.1f}s")
    trgm = src.execute("SELECT SUM(pgsize)/1024/1024.0 FROM dbstat WHERE name LIKE 'events_trgm%'").fetchone()[0]
    print(f"对照：events_trgm 现在 = {trgm:.0f} MB")
    if trgm:
        print(f"比例：term 表 / trgm = {size/1024/1024/trgm:.2f}x（≤0.38x 才算过 120 MB 那条线）")

    if not os.path.exists(args.needles):
        print(f"\n（没有评测集 {args.needles}，跳过覆盖量测）")
        return 0

    # 文档频率：通用词（run / error）在 1.4M 行里到处都是，查出来只加噪声
    df = {}
    if args.df_max:
        t_df = time.time()
        for term, c in dst.execute("SELECT term, COUNT(*) FROM event_terms GROUP BY term"):
            df[term] = c
        print(f"（df 表 {len(df)} 个 term，{time.time()-t_df:.1f}s；查询侧丢弃 df > {args.df_max} 的词）")

    print("\n== ③ needles 覆盖（只用 term 查表，能不能捞到正确答案）")
    stats = {}
    q_no_term = 0
    trgm_only = 0
    total = 0
    for line in open(args.needles):
        line = line.strip()
        if not line:
            continue
        d = json.loads(line)
        if d.get("label_issue") or not d.get("expect_session"):
            continue
        kind = d.get("kind", "?")
        st = stats.setdefault(kind, {"n": 0, "any": 0, "h1": 0, "h3": 0, "h8": 0})
        st["n"] += 1
        total += 1
        terms = q_terms(d["q"])
        if df:
            terms = [t for t in terms if df.get(t, 0) <= args.df_max] or terms
        if not terms:
            q_no_term += 1
        # 按命中事件数给会话排序（term 命中 → 会话分）
        weight = {}
        for t in terms:
            rows = dst.execute(
                "SELECT event_id FROM event_terms WHERE term = ? LIMIT 400", (t,)).fetchall()
            for (eid,) in rows:
                sid = ev2sess.get(eid)
                if sid:
                    weight[sid] = weight.get(sid, 0) + 1
        order = [s for s, _ in sorted(weight.items(), key=lambda kv: -kv[1])[:200]]
        expect = d["expect_session"]
        pos = next((i for i, s in enumerate(order) if s.startswith(expect[:8])), -1)
        if pos >= 0:
            st["any"] += 1
            st["h1"] += pos < 1
            st["h3"] += pos < 3
            st["h8"] += pos < 8
        # trgm 能命中、term 抽不出来的题（真损失）
        hits = src.execute(
            "SELECT id, text_norm FROM events WHERE session_id = ? AND instr(text_norm, ?) > 0 LIMIT 5",
            (expect, " ".join(d["q"].lower().split()))).fetchall()
        if hits:
            ok = False
            for hid, htext in hits:
                for t, _ in extract(htext or ""):
                    if t in terms:
                        ok = True
                        break
                if ok:
                    break
            if not ok:
                trgm_only += 1
    print(f"共 {total} 题 · 查询里抽不出任何 term 的 {q_no_term} 题 · "
          f"trgm 能命中但 term 抽不出来的 {trgm_only} 题")
    print(f"{'kind':8s} {'n':>4s} {'捞出':>5s} {'@1':>5s} {'@3':>5s} {'@8':>5s}")
    for kind, st in sorted(stats.items()):
        print(f"{kind:8s} {st['n']:4d} {st['any']:5d} {st['h1']:5d} {st['h3']:5d} {st['h8']:5d}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
