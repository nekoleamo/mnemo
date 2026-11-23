#!/usr/bin/env python3
"""逐 mode 的返回预算自测（M0 #7 验收）。

用法：python3 bench/budget.py [--bin /tmp/mnemo-bin] [--db mnemo.db] [--repeat 3]
对 30 条 golden query 各跑一遍 5 个 mode，报字节/token 分位与超预算次数。
"""
import argparse
import json
import os
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
MODES = ["recall", "context", "fix", "orient", "blame"]
BUDGET = {"recall": 4096, "context": 2048, "fix": 800, "orient": 600, "blame": 1536}


def load_golden():
    with open(os.path.join(HERE, "golden", "queries.jsonl"), encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


def pct(vals, p):
    vals = sorted(vals)
    return vals[min(len(vals) - 1, int((len(vals) - 1) * p))]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", default="/tmp/mnemo-bin")
    ap.add_argument("--db", default=os.path.join(os.path.dirname(HERE), "mnemo.db"))
    ap.add_argument("--repeat", type=int, default=3)
    ap.add_argument("--out", default="")
    args = ap.parse_args()

    golden = load_golden()
    lines = ["## 逐 mode 返回预算（M0 #7 验收）\n",
             "| mode | 预算 | p50 B | p95 B | max B | p95 token | 超预算次数 | no_hits |",
             "|---|---|---|---|---|---|---|---|"]
    ok = True
    for m in MODES:
        byts, toks, lat, over, nohit = [], [], [], 0, 0
        for g in golden:
            for _ in range(max(1, args.repeat)):
                out = subprocess.run(
                    [args.bin, "recall", g["q"], "--db", args.db, "--mode", m, "--json"],
                    capture_output=True, text=True, check=True).stdout
                r = json.loads(out)
                byts.append(r["bytes"])
                toks.append(r["est_tokens"])
                lat.append(r["stats"]["latency_ms"])
                if r["bytes"] > BUDGET[m]:
                    over += 1
                if r.get("no_hits"):
                    nohit += 1
            if over:
                break
        if over:
            ok = False
        lines.append("| %s | %d B | %d | %d | %d | %d | %d | %d/%d |" % (
            m, BUDGET[m], pct(byts, 0.5), pct(byts, 0.95), max(byts), pct(toks, 0.95), over, nohit, len(golden)))
    lines.append("")
    lines.append("延迟（全 mode 合并）：p50 %d ms / p95 %d ms" % (pct(lat, 0.5), pct(lat, 0.95)))
    lines.append("")
    lines.append("结论：" + ("全部 mode 都在预算内" if ok else "**有 mode 超预算**"))
    text = "\n".join(lines)
    print(text)
    if args.out:
        with open(args.out, "w", encoding="utf-8") as f:
            f.write(text + "\n")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
