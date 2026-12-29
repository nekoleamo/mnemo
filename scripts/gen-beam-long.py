#!/usr/bin/env python3
"""生成本机「BEAM 风格长程」评测子集（beam-long-*）。

为什么要有这套集（P6，2026-12-26）：
  mnemo 自带八套集都是"近期/短程"语料（needles-950 等从最近会话抽词），
  测不到「记忆压在很久以前、库里有大量更新会话当干扰」的长程场景。
  Supermemory BEAM 那类长程基准需要外部数据（不随仓库发布），
  这里先用**本机语料**造一个同形的长程子集：
  - 真值只取**最老的一批会话**（长程：离最新会话最远）；
  - 查询词是只在那个老会话里出现过的稀有标识符（与 needles 同一套唯一真值判据）；
  - 因此 `bench verify` 的「真值唯一」检查同样适用，原有 exclude-sessions 规则照旧执行。

用法：
  python3 scripts/gen-beam-long.py --db ~/.mnemo/weekly-snap/bench-auto-20261226-044651-66952.db \
      --out bench/golden/beam-long-30.jsonl --n 30 \
      --exclude-file bench/golden/exclude-sessions.txt

产物不入库（.gitignore 已排除 bench/golden/*.jsonl）；集名在 bench/golden/eval-sets.txt 注册。
"""
import argparse
import json
import os
import re
import sqlite3
import sys


TOKEN_RE = re.compile(r"[A-Za-z][A-Za-z0-9_.\-/]{5,}")


def load_excludes(path):
    out = []
    if not path or not os.path.exists(path):
        return out
    for line in open(path):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        out.append(line.split()[0])
    return out


def excluded(sid, prefixes):
    return any(sid == p or sid.startswith(p) for p in prefixes)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", required=True)
    ap.add_argument("--out", default="bench/golden/beam-long-30.jsonl")
    ap.add_argument("--n", type=int, default=30)
    ap.add_argument("--old-frac", type=float, default=0.5,
                    help="只在这些最老的会话里取真值（长程：离最新会话最远的一段）")
    ap.add_argument("--exclude-file", default="bench/golden/exclude-sessions.txt")
    args = ap.parse_args()

    uri = "file:" + os.path.abspath(args.db) + "?mode=ro"
    con = sqlite3.connect(uri, uri=True)
    excl = load_excludes(args.exclude_file)

    # deleted_at IS NULL：软删会话事件还在 events 里，但召回侧（retrieve.go）按它丢弃 ——
    # 选它作真值就是结构性不可答的题（2026-12-29 审查）。
    sessions = con.execute(
        "SELECT id, COALESCE(started_at,0) FROM sessions WHERE deleted_at IS NULL"
        " ORDER BY started_at ASC, id"
    ).fetchall()
    if not sessions:
        sys.exit("库里没有会话")
    cutoff = max(1, int(len(sessions) * args.old_frac))
    old = sessions[:cutoff]

    rows, seen_terms = [], set()
    for sid, started in old:
        if excluded(sid, excl) or len(rows) >= args.n:
            continue
        texts = [t[0] for t in con.execute(
            "SELECT text_norm FROM events WHERE session_id = ?1", (sid,))]
        if not texts:
            continue
        cand = []
        for t in texts:
            for tok in TOKEN_RE.findall(t or ""):
                tok = tok.lower()
                if tok in seen_terms or len(tok) < 6 or tok.isdigit():
                    continue
                cand.append(tok)
        # 去重并优先更长/更"标识符"的词
        cand = sorted(set(cand), key=lambda x: (-len(x), x))
        picked = None
        for tok in cand[:200]:
            n = con.execute(
                "SELECT COUNT(DISTINCT session_id) FROM events WHERE instr(text_norm, ?1) > 0",
                (tok,)).fetchone()[0]
            if n == 1:
                picked = tok
                break
        if not picked:
            continue
        seen_terms.add(picked)
        rows.append({"q": picked, "kind": "beam-long", "expect_session": sid,
                     "started_at": started})
    con.close()

    if not rows:
        sys.exit("没造出任何长程样本（老会话太少或词都不唯一）")
    os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
    with open(args.out, "w") as f:
        f.write("# beam-long：BEAM 风格长程子集（真值只取最老的一段会话；"
                "查询词是只在该会话出现过的稀有标识符）\n")
        f.write("# 生成：python3 scripts/gen-beam-long.py --db <snapshot.db> --out %s\n"
                % os.path.basename(args.out))
        for r in rows:
            f.write(json.dumps({k: r[k] for k in ("q", "kind", "expect_session")},
                               ensure_ascii=False) + "\n")
    print(f"beam-long：{len(rows)} 条（取自最老 {cutoff}/{len(sessions)} 个会话）→ {args.out}")


if __name__ == "__main__":
    main()
