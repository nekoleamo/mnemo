"""上界测试：让 flash 当 listwise 重排评委，看"完美重排"还能捞回多少。

为什么需要这一步：候选里确实有 22/60 条期望会话躺在 rank 2-3，看起来"差一步"。
但那只说明"它在这批候选里"，不说明"重排器能认出来"。若连强模型都认不出，
那所谓余量是词面巧合，不该为它花 1.3 s/段的代价。
"""
import json
import os
import subprocess
import sys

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


def main():
    n = int(sys.argv[1]) if len(sys.argv) > 1 else 10
    rows = [json.loads(l) for l in open(os.path.join(OUT, "candidates.jsonl"), encoding="utf-8")]
    rows = rows[:n]
    payload = []
    for r in rows:
        docs = "\n".join("%d. %s" % (i + 1, x["text"].replace("\n", " ")[:300])
                         for i, x in enumerate(r["rows"][:20]))
        payload.append({"q": r["q"], "expect": r["expect"],
                        "payload": PROMPT.format(q=r["q"], docs=docs)})
    inp = os.path.join(OUT, "judge-in.jsonl")
    out = os.path.join(OUT, "judge-out.jsonl")
    with open(inp, "w", encoding="utf-8") as f:
        for p in payload:
            f.write(json.dumps(p, ensure_ascii=False) + "\n")
    r = subprocess.run([sys.executable, BATCH, "--in", inp, "--field", "payload",
                        "--prompt", "{text}", "--model", JUDGE_MODEL,
                        "--max-tokens", "200", "--concurrency", "4", "--timeout", "120",
                        "--out", out, "--quiet"], capture_output=True, text=True)
    if r.returncode != 0:
        sys.exit("批处理失败：" + r.stderr[-400:])
    res = [json.loads(l) for l in open(out, encoding="utf-8") if l.strip()]
    hit1 = hit3 = hit8 = 0
    for p, item in zip(payload, res):
        raw = (item.get("out") or item.get("result") or "").strip()
        order = []
        for tok in raw.replace("，", ",").split(","):
            tok = tok.strip().strip("。.")
            if tok.isdigit():
                order.append(int(tok) - 1)
        if not order:
            continue
        idx = payload.index(p)
        cands = rows[idx]["rows"]
        ranked = [cands[i] for i in order if 0 <= i < len(cands)]
        for k, acc in ((1, "h1"), (3, "h3"), (8, "h8")):
            if any(x["sid"].startswith(p["expect"][:8]) for x in ranked[:k]):
                if acc == "h1":
                    hit1 += 1
                elif acc == "h3":
                    hit3 += 1
                else:
                    hit8 += 1
    print("上界重排（flash listwise）hit@1/3/8 = %d/%d/%d/%d" % (n, hit1, hit3, hit8))


if __name__ == "__main__":
    main()
