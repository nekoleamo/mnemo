"""listwise 重排的参数扫描：候选数（top）与摘要长度（chars）怎么影响收益。

为什么先扫参数再写实现：上界测出 hit@1 18→45（top-20 × 300 字），但 16 s/查询是
免费通道的延迟。如果 top-8 × 200 字还能保住大部分收益，prompt 只有 1/3，
本地 4B 完全可能 3 s 跑完 —— 那就不该走"16 s 的外部命令"路线。
title-only 这一组是要验证 §43 的猜想：bge 失败是因为喂了工具输出切片（段落噪声），
而 title 是**会话级**摘要。

用法：
  python3 scripts/rerank_sweep.py --top 8  --chars 200 --field text
  python3 scripts/rerank_sweep.py --top 20 --chars 0   --field title   # 0 = 不截断
"""
import argparse
import json
import os
import subprocess
import sys
import time

OUT = "/tmp/rerank-ab"
BATCH = os.environ.get("FREE_BATCH") or ""
if not BATCH:
    sys.exit("需要 FREE_BATCH 指向批处理入口（读 JSONL 的 payload、写 out），形如 `FREE_BATCH=/path/to/batch.py`，见 bench/bench.conf")
RERANK_URL = os.environ.get("RERANK_URL", "http://127.0.0.1:18202/rerank")
JUDGE_MODEL = os.environ.get("RERANK_MODEL", "aiping/GLM-4.7-Flash")
PROMPT = """下面是一个用户问题，和若干条候选记忆（编号 + 摘要）。按"能否回答这个问题"给候选排序。
只输出编号，从最相关到最不相关，逗号分隔，不要解释。

问题：{q}

候选：
{docs}

只输出编号："""


def load(n=None):
    rows = [json.loads(l) for l in open(os.path.join(OUT, "candidates.jsonl"), encoding="utf-8")]
    return rows[:n] if n else rows


def doc_of(row, field, chars):
    """按字段取候选摘要。title = 会话标题（会话级），text = 标题+代表事件切片（段落级）。"""
    if field == "title":
        # 候选文件里的 text 是 "标题\n正文"；title-only 取第一行
        t = row["text"].split("\n", 1)[0].strip()
    else:
        t = row["text"].replace("\n", " ").strip()
    if chars:
        t = t[:chars]
    return t


def hits(seq, expect, k):
    return any(x["sid"].startswith(expect[:8]) for x in seq[:k])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--top", type=int, default=8, help="送进重排的候选数")
    ap.add_argument("--chars", type=int, default=200, help="每条摘要截断字数（0=不截）")
    ap.add_argument("--field", default="text", choices=["text", "title"], help="用哪个字段当摘要")
    ap.add_argument("--n", type=int, default=60, help="跑几题")
    ap.add_argument("--model", default=JUDGE_MODEL)
    args = ap.parse_args()

    rows = load(args.n)
    payload = []
    for r in rows:
        docs = "\n".join("%d. %s" % (i + 1, doc_of(x, args.field, args.chars))
                         for i, x in enumerate(r["rows"][:args.top]))
        payload.append({"q": r["q"], "expect": r["expect"],
                        "payload": PROMPT.format(q=r["q"], docs=docs)})
    tag = "%s-top%d-%s" % (args.field, args.top, args.chars or "full")
    inp = os.path.join(OUT, "sweep-in-%s.jsonl" % tag)
    outp = os.path.join(OUT, "sweep-out-%s.jsonl" % tag)
    with open(inp, "w", encoding="utf-8") as f:
        for p in payload:
            f.write(json.dumps(p, ensure_ascii=False) + "\n")
    t0 = time.time()
    r = subprocess.run([sys.executable, BATCH, "--in", inp, "--field", "payload",
                        "--prompt", "{text}", "--model", args.model,
                        "--max-tokens", "200", "--concurrency", "4", "--timeout", "120",
                        "--out", outp, "--quiet"], capture_output=True, text=True)
    if r.returncode != 0:
        sys.exit("批处理失败：" + r.stderr[-400:])
    elapsed = time.time() - t0
    res = [json.loads(l) for l in open(outp, encoding="utf-8") if l.strip()]

    base = [0, 0, 0]
    rank = [0, 0, 0]
    prompt_chars = sum(len(p["payload"]) for p in payload) / max(1, len(payload))
    fail = 0
    for row, item in zip(rows, res):
        for i, k in enumerate((1, 3, 8)):
            if hits(row["rows"], row["expect"], k):
                base[i] += 1
        raw = (item.get("out") or item.get("result") or "").strip()
        order = [int(t.strip().strip("。.")) - 1 for t in raw.replace("，", ",").split(",")
                 if t.strip().strip("。.").isdigit()]
        if not order:
            fail += 1
            cands = row["rows"]
        else:
            cands = [row["rows"][i] for i in order if 0 <= i < len(row["rows"])]
        for i, k in enumerate((1, 3, 8)):
            if hits(cands, row["expect"], k):
                rank[i] += 1
    n = len(rows)
    print("== %s（%d 题，prompt 均 %.0f 字，解析失败 %d，总耗时 %.0f s ≈ %.1f s/题）"
          % (tag, n, prompt_chars, fail, elapsed, elapsed / n))
    print("   baseline hit@1/3/8 = %d/%d/%d" % tuple(base))
    print("   rerank   hit@1/3/8 = %d/%d/%d" % tuple(rank))
    json.dump({"tag": tag, "n": n, "baseline": base, "rerank": rank,
               "prompt_chars": prompt_chars, "sec_per_q": elapsed / n, "parse_fail": fail},
              open(os.path.join(OUT, "sweep-%s.json" % tag), "w"), ensure_ascii=False, indent=1)


if __name__ == "__main__":
    main()
