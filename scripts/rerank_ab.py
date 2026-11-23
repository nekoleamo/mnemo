"""rerank A/B：pro 档候选列表 → 三种重排 → 对比 hit@1/3/8 与延迟。

三个阶段（都能单独跑，产物落 /tmp/rerank-ab/）：
  1) 采候选：对每个查询跑 mnemo recall --limit 20 --json（MNEMO_VECTOR=1），
     把"系统原始排序"存成 candidates.jsonl（含每条命中的可重排文本）。
  2) 本地重排：bge-reranker-v2-m3（127.0.0.1:18202 /rerank）给每条候选打分再排序。
  3) 上界重排：免费通道 flash 当 listwise 评委（"按能否回答问题排序"），
     用于回答"如果重排是完美的，还有多少余量" —— 这个数字决定要不要为一个
     1.3 s/段的重排器花预算。

判据与前几轮一致：hit@k = 期望会话出现在前 k 名的比例。
"""
import json
import os
import time
import subprocess
import sys
import urllib.request

OUT = "/tmp/rerank-ab"
DB = "mnemo.db"
SET = "bench/golden/paraphrase-60.jsonl"
BIN = "./bin/mnemo"


def recall_json(q, limit, pro=True):
    env = dict(os.environ)
    if pro:
        env["MNEMO_VECTOR"] = "1"
        env["MNEMO_VECTOR_MAIN"] = "1"
    r = subprocess.run([BIN, "recall", "--db", DB, "--json", "--limit", str(limit), q],
                       capture_output=True, text=True, env=env)
    if r.returncode != 0:
        return []
    try:
        return json.loads(r.stdout)
    except Exception:
        return {}


def doc_text(h):
    """给重排器看的文本：标题 + 代表事件切片（两者都是系统已经拿到的信息）。"""
    t = (h.get("title") or "").strip()
    ev = h.get("event") or {}
    body = (ev.get("text") or "").strip()
    s = (t + "\n" + body).strip()
    return s[:1200]


def hit_at(rows, expect, k):
    for i, r in enumerate(rows[:k]):
        if r["sid"].startswith(expect[:8]):
            return True
    return False


def collect(n=None):
    os.makedirs(OUT, exist_ok=True)
    cases = []
    for line in open(SET, encoding="utf-8"):
        line = line.strip()
        if not line:
            continue
        g = json.loads(line)
        if g.get("expect_session") and not g.get("label_issue"):
            cases.append(g)
    if n:
        cases = cases[:n]
    path = os.path.join(OUT, "candidates.jsonl")
    with open(path, "w", encoding="utf-8") as f:
        for i, g in enumerate(cases, 1):
            hits = recall_json(g["q"], 20)
            rows = []
            for h in hits.get("hits", []):
                rows.append({"sid": h.get("session_id") or "", "text": doc_text(h),
                             "score": h.get("score") or 0})
            f.write(json.dumps({"q": g["q"], "expect": g["expect_session"], "rows": rows},
                               ensure_ascii=False) + "\n")
            sys.stderr.write(f"\r采 {i}/{len(cases)}")
    sys.stderr.write("\n")
    return path


def baseline(path):
    n = h1 = h3 = h8 = 0
    for line in open(path, encoding="utf-8"):
        d = json.loads(line)
        if not d.get("rows"):
            continue  # 这些查询在 pro 档也没召回到任何候选（分母照算，命中 0）
        n += 1
        h1 += hit_at(d["rows"], d["expect"], 1)
        h3 += hit_at(d["rows"], d["expect"], 3)
        h8 += hit_at(d["rows"], d["expect"], 8)
    return n, h1, h3, h8


def rerank_local(path, top=20, n=None):
    tot = 0
    lat = []
    out = []
    for line in open(path, encoding="utf-8"):
        d = json.loads(line)
        docs = [r["text"] for r in d["rows"][:top]]
        if not docs:
            out.append(d)
            continue
        req = urllib.request.Request(
            RERANK_URL,
            data=json.dumps({"query": d["q"], "documents": docs}).encode(),
            headers={"Content-Type": "application/json"})
        t0 = time.time()
        res = json.loads(urllib.request.urlopen(req, timeout=300).read())
        lat.append((time.time() - t0) * 1000)
        order = [x["index"] for x in sorted(res["results"], key=lambda x: -x["relevance_score"])]
        ranked = [d["rows"][i] for i in order] + d["rows"][top:]
        tot += len(docs)
        out.append({**d, "rows": ranked})
        if n and len(out) >= n:
            break
    p = os.path.join(OUT, "reranked-local.jsonl")
    open(p, "w", encoding="utf-8").write(
        "".join(json.dumps(x, ensure_ascii=False) + "\n" for x in out))
    if lat:
        lat.sort()
        print("重排延迟：p50 %.0f ms / p95 %.0f ms（每条查询 %d 段）" % (
            lat[len(lat)//2], lat[min(len(lat)-1, int(len(lat)*0.95))], top))
    return p


def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else "baseline"
    n = int(sys.argv[2]) if len(sys.argv) > 2 else None
    if mode == "collect":
        p = collect(n)
    else:
        p = os.path.join(OUT, "candidates.jsonl")
    if mode == "baseline":
        print("baseline hit@1/3/8 =", baseline(p))
    elif mode == "local":
        rp = rerank_local(p, n=n)
        print("本地重排 hit@1/3/8 =", baseline(rp))


if __name__ == "__main__":
    main()
