#!/usr/bin/env python3
"""校验 doc 评测集的真值没有漂移（A0，2026-11-29）。

为什么需要它：doc-30 的真值是「哪份文件」，而 `phrase` 是"这条真值当时确实成立"的证据。
文件被改名、段落被删、代码被重构都会让真值悄悄失效 —— 失效的评测集最坏的地方不是分数难看，
是它**还是会给一个分数**，然后被当成"现状"。

三件事：
  1. 文件在磁盘上存在（按仓库根解析 rel）；
  2. phrase 仍然逐字出现在那个文件里（大小写敏感：中文/标识符都按原文）；
  3. 可选 --db：那个 rel 在库里被索引过（否则 bench doc 永远判它"没命中"，分母被悄悄拉低）。

用法：
  python3 scripts/verify-doc-golden.py                       # 校验 bench/golden/doc-30.jsonl
  python3 scripts/verify-doc-golden.py --set X.jsonl --db mnemo.db
退出码：0 全对；1 有漂移（逐条打印哪个环节坏了）。
"""

from __future__ import annotations

import argparse
import json
import os
import sqlite3
import sys


def load(path: str) -> list[dict]:
    out = []
    with open(path, encoding="utf-8") as f:
        for line_no, line in enumerate(f, 1):
            s = line.strip()
            if not s or s.startswith("#"):
                continue
            try:
                c = json.loads(s)
            except json.JSONDecodeError as e:
                raise SystemExit(f"{path}:{line_no}: 不是合法 JSON：{e}")
            for k in ("q", "kind", "rel"):
                if not c.get(k):
                    raise SystemExit(f"{path}:{line_no}: 缺 {k}（真值是文件，没有 rel 就没法判对错）")
            out.append(c)
    return out


def indexed_rels(db_path: str) -> set[str]:
    con = sqlite3.connect("file:" + __import__("urllib.parse").parse.quote(os.path.abspath(db_path), safe="/") + "?mode=ro", uri=True)
    try:
        return {r[0] for r in con.execute("SELECT DISTINCT rel FROM docs")}
    finally:
        con.close()


def main() -> int:
    ap = argparse.ArgumentParser(description="校验 doc 评测集的真值（文件 + 短语）没有漂移")
    ap.add_argument("--set", default="bench/golden/doc-30.jsonl", help="评测集")
    ap.add_argument("--root", default=".", help="仓库根（rel 相对它解析）")
    ap.add_argument("--db", default="", help="可选：同时校验 rel 在库里被索引过")
    args = ap.parse_args()

    cases = load(args.set)
    rels = indexed_rels(args.db) if args.db else None
    bad = 0
    for c in cases:
        targets = [c["rel"]] + list(c.get("also") or [])
        phrase = c.get("phrase", "")
        problems = []
        for rel in targets:
            full = os.path.join(args.root, rel)
            if not os.path.exists(full):
                problems.append(f"文件不存在：{rel}")
                continue
            if phrase:
                try:
                    body = open(full, encoding="utf-8", errors="replace").read()
                except OSError as e:
                    problems.append(f"读不了 {rel}：{e}")
                    continue
                if phrase not in body:
                    problems.append(f"{rel} 里已没有短语：{phrase!r}")
            if rels is not None and rel not in rels:
                problems.append(f"库里没索引过 {rel}（跑 mnemo doc index）")
        if problems:
            bad += 1
            print(f"✗ {c['kind']:<4} {c['rel']:<34} {'；'.join(problems)}  ← {c['q']}")
        else:
            print(f"✓ {c['kind']:<4} {c['rel']:<34} {c['q']}")
    print(f"\n{len(cases) - bad}/{len(cases)} 条真值仍然成立" + ("" if bad == 0 else f"，{bad} 条要修"))
    return 0 if bad == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
