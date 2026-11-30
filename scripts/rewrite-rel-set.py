#!/usr/bin/env python3
"""把 `bench relset` 的题面从「笔记标题照抄」改写成「人话问法」（免费档批量，0 元）。

为什么必须改写（2026-11-30 实测，这是让关系评测有效的关键一步）：

  题面 = 源笔记标题照抄     12 题 · hit@3 6/12 = 50% · hit@8 11/12 = 92%
  题面 = 免费档改写成问句    36 题 · hit@3 5/36 = 14% · hit@8 18/36 = 50%

标题照抄等于把笔记自己的词喂给词法通道，基线虚高到 50%，关系通道的天花板只剩一半 ——
这也是文献里对合成题的批评（synthetic data 不反映真实用户措辞）在本地语料上的具体表现。

改写后人话题的**理论可救面**（源笔记已进候选、对端不在前 3）：25/36 = 69%，
其中 15 题的对端连前 8 都没进。这正是关系通道该干的活。

用法：
  python3 scripts/rewrite-rel-set.py --in bench/golden/rel-set.jsonl \
      --out bench/golden/rel-set-human.jsonl [--per-q 3]

约定：
  - 依赖 ~/.pi/agent/local/free-batch.py（免费档批量通道，密钥它自己取，不打印）；
  - 每题要 3 种问法；模型少给了就**保留原题**补齐（不偷偷丢样本）；
  - 输出沿用原题的 expect_session / note（真值不变，只换 q）。
"""

from __future__ import annotations

import argparse
import json
import pathlib
import subprocess
import sys
import tempfile

PROMPT = """下面是一条技术笔记的标题。请模拟真实用户会怎么问，改写出 3 条问题。

要求：
- 每条一行，中文，10~25 字
- **换掉一半以上的措辞**（不要整句照抄原标题）
- 但保留 1~2 个最能定位它的关键词（人名/文件名/数字/术语）
- 不要编号、不要解释、不要引号、不要 markdown

标题：{text}"""

FREE_BATCH = pathlib.Path.home() / ".pi/agent/local/free-batch.py"


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--in", dest="src", default="bench/golden/rel-set.jsonl")
    ap.add_argument("--out", dest="dst", default="bench/golden/rel-set-human.jsonl")
    ap.add_argument("--per-q", type=int, default=3, help="每题要几种问法")
    args = ap.parse_args()

    if not FREE_BATCH.exists():
        print(f"找不到 {FREE_BATCH}（免费档批量通道）", file=sys.stderr)
        return 1
    rows = [json.loads(line) for line in open(args.src, encoding="utf-8") if line.strip()]
    if not rows:
        print(f"{args.src} 是空的", file=sys.stderr)
        return 1

    with tempfile.TemporaryDirectory() as td:
        td = pathlib.Path(td)
        (td / "q.jsonl").write_text(
            "".join(json.dumps({"i": i, "payload": r["q"]}, ensure_ascii=False) + "\n"
                    for i, r in enumerate(rows)), encoding="utf-8")
        (td / "prompt.txt").write_text(PROMPT, encoding="utf-8")
        subprocess.run([sys.executable, str(FREE_BATCH),
                        "--in", str(td / "q.jsonl"), "--field", "payload",
                        "--prompt-file", str(td / "prompt.txt"),
                        "--out", str(td / "out.jsonl"), "--concurrency", "4"], check=True)
        got = {json.loads(line)["i"]: json.loads(line)
               for line in open(td / "out.jsonl", encoding="utf-8")}

    out, fallback = [], 0
    for i, r in enumerate(rows):
        qs = [x.strip() for x in (got.get(i, {}).get("out") or "").split("\n") if x.strip()]
        for q in qs[: args.per_q]:
            out.append({**r, "q": q, "note": r.get("note", "") + "；改写"})
        # 改写失败/给少了：保留原题补齐，别偷偷丢样本（丢样本 = 分母悄悄变了）
        while len(qs) < args.per_q:
            out.append(r)
            fallback += 1
            qs.append("")

    pathlib.Path(args.dst).write_text(
        "".join(json.dumps(r, ensure_ascii=False) + "\n" for r in out), encoding="utf-8")
    print(f"已写 {args.dst}：{len(out)} 题（{len(rows)} 组 × {args.per_q}，"
          f"其中 {fallback} 条因改写失败沿用原题）")
    print("跑基线：mnemo bench eval --db <库> --set " + args.dst)
    return 0


if __name__ == "__main__":
    sys.exit(main())
