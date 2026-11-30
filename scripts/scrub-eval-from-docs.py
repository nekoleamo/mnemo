#!/usr/bin/env python3
"""把 docs 里泄漏的**评测题面原文**整句换成占位符（转公开前的隐私清理）。

为什么需要：评测集是从真实会话造的题，题面里带着「作者问过什么」+ 会话路径。
项目自己的纪律是「不打印查询原文」，但历史上 docs 还是漏了十几处（2026-11-27 实测 16 个文件）。

判据三层（缺一层就会误杀，2026-11-30 实测：只靠第一层时报 85 处，实际全是误杀）：
  1. **题面≥12 字**：短词在任何文章里都会自然出现，替换它等于写花正文；
  2. **不是标识符/命令**：纯 ASCII 无空白的（`MNEMO_VECTOR_TIMEOUT_MS`、`/tmp/x`）与
     以 CLI 开头的（`mnemo maintain`、`git log`）**在 docs 里是正文**；
  3. **不在代码块 / 行内代码里**：那里放的就是命令与示例。
  三道全过才替换成 `……`。修完这三层后本仓 docs 是 **0 处** —— 也就是说以前报的 85 处
  没有一处是真题面泄漏，全是旋钮表与环境变量表。

为什么不用模糊/子串匹配：短题（如两个字）在任何文章里都会自然出现，替换它等于破坏正文。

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
import re
import sys

MIN_RUNES = 12          # 少于这个长度的题面不碰（短词会自然出现在正文里）
PLACEHOLDER = "……"

# 标识符型题面（纯 ASCII、无空白）：环境变量名、命令、路径、包名。
#
# 为什么要额外跳掉它们（2026-11-30 实测）：评测集里有“你问过 MNEMO_VECTOR_TIMEOUT_MS 怎么配”
# 这种题，`q` 字段可能就是那个变量名本身 —— 而它在 docs 里是**真正要写的东西**。
# 直接整串替换会把环境变量表、旋钮表犁成 `……`，文档就废了。人话题面（含中文或含空格）不受影响。
IDENT_ONLY = re.compile(r"^[\x20-\x7e]+$")


def looks_like_identifier(q: str) -> bool:
    """纯 ASCII 且无空白 → 当成标识符/命令/路径，不当题面处理。"""
    return bool(IDENT_ONLY.match(q)) and " " not in q


# 命令型题面（`mnemo maintain`、`git log -1` …）：评测集里真的存在“直接拿命令当查询”的样本。
CLI_PREFIX = re.compile(
    r"^(mnemo|git|go|npm|pnpm|uv|brew|python3?|bash|sh|zsh|curl|sqlite3|docker|make|go test)\s"
)


def in_code_region(text: str, i: int) -> bool:
    """匹配位置是否在代码块 / 行内代码里。

    那里是**命令与示例**，出现在 docs 里是应该的；真正的题面泄漏总在正文或表格的
    陈述句里。这是第二道滚河（第一道是 looks_like_identifier）。

    代码块用**行首扫描**判，不用 `text.count("```")` 的奇偶：正文里提到“用 ``` 包起来”
    这种事会让引号计数对不上（2026-11-30 实测：教程.md 里一个块的 fence 计数是偶数，
    结果块内命令被当成正文题面）。
    """
    in_block = False
    head = text[:i].split("\n")
    for line in head[:-1]:  # 最后一段是当前行，未写完，不算
        if line.lstrip().startswith("```"):
            in_block = not in_block
    if in_block:
        return True
    line_start = text.rfind("\n", 0, i) + 1
    return text[line_start:i].count("`") % 2 == 1


def scrub(text: str, qs: list[str]) -> tuple[str, int]:
    """把**正文里**的题面替换成占位符，返回（新文本，命中数）。

    逐个位置判，不用 `str.replace`（整串替换会把命令、示例、表格里的参数名一起犁掉）。
    """
    hits = 0
    for q in qs:
        if CLI_PREFIX.match(q):
            continue
        idx = 0
        while True:
            i = text.find(q, idx)
            if i < 0:
                break
            if in_code_region(text, i):
                idx = i + len(q)
                continue
            text = text[:i] + PLACEHOLDER + text[i + len(q):]
            hits += 1
            idx = i + len(PLACEHOLDER)
    return text, hits


def load_questions(set_dir: str) -> list[str]:
    """读出评测集里所有问题（整串，去重，按长度降序：先替换长的，避免被短的切碎）。

    标识符型题面在这里就剔掉（见 looks_like_identifier），而不是在替换时再判 ——
    这样 dry 报出的“会替换 N 处”就是真实要改的量。
    """
    qs: set[str] = set()
    skipped = 0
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
                if not q or len(q) < MIN_RUNES:
                    continue
                if looks_like_identifier(q):
                    skipped += 1
                    continue
                qs.add(q)
    if skipped:
        print(f"跳过 {skipped} 条标识符型题面（纯 ASCII 无空白：变量名/命令/路径，它们在 docs 里是正文）")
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
        new, hits = scrub(text, qs)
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
