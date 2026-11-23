#!/usr/bin/env python3
"""把 docs 里泄漏的**评测题面原文**整句换成占位符（转公开前的隐私清理）。

为什么需要：评测集是从真实会话造的题，题面里带着「作者问过什么」+ 会话路径。
项目自己的纪律是「不打印查询原文」，但历史上 docs 还是漏了十几处（2026-11-27 实测 16 个文件）。

判据与 `mnemo feedback purge-eval` 一致：**整串精确匹配**（拿 bench/golden 里的 q 逐个在文里找）。
不做模糊/子串匹配 —— 短题（如两个字）在任何文章里都会自然出现，替换它等于破坏正文。

用法：
    python3 scripts/scrub-eval-from-docs.py --dry     # 只看会改哪些文件、改几处
    python3 scripts/scrub-eval-from-docs.py --apply   # 就地替换（先 git commit，改完审 diff）

注意：
  · 只处理 `docs/` 下的 *.md；README 不扫（它从来不该出现题面）。
  · 少于 MIN_RUNES 的题跳过：那是"短词"不是"题面"，替换它会把正文写花。
  · 替换成 `……`（与 `bench contaminate` 对会话标题做的事一致），保留其余论证。
"""

from __future__ import annotations

import argparse
import glob
import json
import pathlib
import sys

MIN_RUNES = 12          # 少于这个长度的题面不碰（短词会自然出现在正文里）
PLACEHOLDER = "……"


def load_questions(set_dir: str) -> list[str]:
    """读出评测集里所有问题（整串，去重，按长度降序：先替换长的，避免被短的切碎）。"""
    qs: set[str] = set()
    for path in glob.glob(f"{set_dir}/*.jsonl"):
        with open(path, encoding="utf-8") as fh:
            for line in fh:
                line = line.strip()
                if not line:
                    continue
                try:
                    row = json.loads(line)
                except Exception:
                    continue
                q = (row.get("q") or "").strip()
                if q and len(q) >= MIN_RUNES:
                    qs.add(q)
    return sorted(qs, key=len, reverse=True)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--set-dir", default="bench/golden", help="评测集目录")
    ap.add_argument("--docs", default="docs", help="要清理的文档目录")
    ap.add_argument("--apply", action="store_true", help="真的写回（默认只演练）")
    ap.add_argument("--dry", action="store_true", help="只演练（默认行为，写在这里方便阅读）")
    args = ap.parse_args()

    qs = load_questions(args.set_dir)
    if not qs:
        print(f"{args.set_dir} 里没有 ≥{MIN_RUNES} 字的题面 —— 没什么可清的（或本机没有评测集）")
        return 0

    total_files = total_hits = 0
    for path in sorted(pathlib.Path(args.docs).rglob("*.md")):
        text = path.read_text(encoding="utf-8", errors="ignore")
        new, hits = text, 0
        for q in qs:
            if q in new:
                hits += new.count(q)
                new = new.replace(q, PLACEHOLDER)
        if not hits:
            continue
        total_files += 1
        total_hits += hits
        print(f"{path}: {hits} 处")
        if args.apply and new != text:
            path.write_text(new, encoding="utf-8")

    verb = "已替换" if args.apply else "会替换（加 --apply 才真改）"
    print(f"\n{verb}：{total_files} 个文件 / {total_hits} 处（判据：整串精确匹配，≥{MIN_RUNES} 字）")
    if not args.apply and total_hits:
        print("建议顺序：git commit 当前状态 → --apply → 审 `git diff docs/` 只看被替换处 → 再 commit")
    return 0


if __name__ == "__main__":
    sys.exit(main())
