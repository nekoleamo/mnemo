#!/usr/bin/env python3
"""mnemo 外部记忆基准适配器（LongMemEval / LoCoMo → pi 会话 → 证据级召回评测）

为什么要有这东西：mnemo 自带 bench 集全是从本机历史造的（短、含标识符、中文多），
自洽但不对外可比，也测不到「多跳 / 时序 / 知识更新 / 弃答」四种能力。
本脚本把公开基准的 haystack 会话转成 pi 会话 JSONL，按证据 id 记分。

用法（日常只走 `scripts/run-eval-ext.sh`，它钉死了 n/seed/mode，见该脚本头注释）：
  python3 scripts/eval-ext.py --dataset lme --set /tmp/longmemeval_s_cleaned.json \
      --n 60 --mode kw --tier base --out /tmp/eval-base.csv
  python3 scripts/eval-ext.py --dataset locomo --set /tmp/locomo10.json --mode raw --tier pro

数据集（约 280 MB）不随仓库发布，需要自备：
  longmemeval_s_cleaned.json / locomo10.json → $MNEMO_EVAL_DATA（默认 ~/Documents/Working/mnemo-bench-data/）
  BEAM 风格 JSON（见 load_beam 注释里的形状）→ --dataset beam --set <文件>

mode:
  raw  原句直接查（诊断：暴露查询侧缺口）
  kw   零模型关键词抽取（停用词 + 最长 6 词），base 档可复现
  vec  pro 档：建向量 + 原句查（需要本地 embedding 服务）

指标：hit@1/3/8、MRR、证据覆盖率 R@8（多证据题）、弃答假阳性、p50/p95 延迟、库体积。
"""
import argparse
import json
from datetime import datetime, timezone
import os
import random
import re
import shutil
import statistics
import sqlite3
import subprocess
import sys
import time
import uuid
from collections import defaultdict

MNEMO = os.environ.get("MNEMO_BIN", os.path.expanduser("~/Documents/Working/mnemo/mnemo"))
STOP = set(
    "what which who when where why how did do does was were is are the a an i my me our your you "
    "of in on at to for with and or but if then that this these those from by about after before "
    "first last have has had been being it its as not no yes can could would should there their "
    "them they we us he she his her".split()
)


_MONTHS = {m: i for i, m in enumerate(
    ("jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"), 1)}
_MONTH_RE = re.compile(
    r"\b(jan(?:uary)?|feb(?:ruary)?|mar(?:ch)?|apr(?:il)?|may|jun(?:e)?|jul(?:y)?"
    r"|aug(?:ust)?|sep(?:t|tember)?|oct(?:ober)?|nov(?:ember)?|dec(?:ember)?)\b", re.I)


def _clock(s):
    """从文本里取 HH:MM（认 12 小时 am/pm）→ (时, 分)；没有时间就 (0, 0)。"""
    # 不能用 \b 锚定小时：ISO 写法「2024-03-04T05:06」的小时紧贴字母 T，\b 不成立，
    # 正则会从冒号后的「06」起错位命中（当成 时:分）。改用「前面不是数字」。
    m = re.search(r"(?<!\d)(\d{1,2}):(\d{2})(?::\d{2})?\s*(?:([ap])\.?m\.?)?", s.lower())
    if not m:
        return 0, 0
    h, mi = int(m.group(1)), int(m.group(2))
    ap = m.group(3)
    if ap == "p" and h < 12:
        h += 12
    elif ap == "a" and h == 12:
        h = 0
    return h, mi


def normalize_ts(v, default="2023-01-01T00:00:00Z"):
    """会话时间戳归一化成 pi 适配器认的 RFC3339 UTC 字符串。

    BEAM 的别名 timestamp/date/date_time 写法不一（ISO、斜杠日期、unix 秒/毫秒、
    LoCoMo 的「1:56 pm on 8 May, 2023」月名写法），原样透传给 parseTS 会认不出→0；
    统一走这里，缺省/认不出回落到 default。
    """
    if isinstance(v, (int, float)) and not isinstance(v, bool) and v:
        sec = float(v) / 1000.0 if abs(v) >= 1e12 else float(v)
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(sec))
    s = str(v or "").strip()
    if not s:
        return default
    iso = s[:-1] + "+00:00" if s.endswith(("Z", "z")) else s
    try:
        dt = datetime.fromisoformat(iso)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    except ValueError:
        pass
    # 月名写法（LoCoMo 的 session_n_date_time：「1:56 pm on 8 May, 2023」/「May 8, 2023」）
    mm = _MONTH_RE.search(s)
    if mm:
        rest = re.sub(r"\d{1,2}:\d{2}(?::\d{2})?", " ", s[:mm.start()] + " " + s[mm.end():])
        y = re.search(r"\b(\d{4})\b", rest)
        d = re.search(r"\b(\d{1,2})(?:st|nd|rd|th)?\b", rest)
        if y and d:
            h, mi = _clock(s)
            mo = _MONTHS[mm.group(1)[:3].lower()]
            return f"{int(y.group(1)):04d}-{mo:02d}-{int(d.group(1)):02d}T{h:02d}:{mi:02d}:00Z"
    m = re.search(r"(\d{4})[/-](\d{1,2})[/-](\d{1,2})", s)
    if m:
        y, mo, d = m.groups()
        h, mi = _clock(s)
        return f"{y}-{int(mo):02d}-{int(d):02d}T{h:02d}:{mi:02d}:00Z"
    return default


def keywords(q):
    ws = [w for w in re.findall(r"[A-Za-z0-9'\u4e00-\u9fff]+", q.lower()) if w not in STOP and len(w) > 2]
    return " ".join(ws[:6]) or q


def write_session(path, sid, ts, turns):
    u = str(uuid.uuid5(uuid.NAMESPACE_URL, sid))
    with open(path, "w") as f:
        f.write(json.dumps({"type": "session", "version": 3, "id": sid, "timestamp": ts, "cwd": "/tmp"}) + "\n")
        for i, (role, text) in enumerate(turns, 1):
            f.write(json.dumps({
                "type": "message", "id": f"{u[:8]}-{i}", "parentId": None, "timestamp": ts,
                "message": {"role": role, "content": text, "timestamp": ts},
            }) + "\n")


def load_lme(path):
    out = []
    for q in json.load(open(path)):
        abs_q = q["question_id"].endswith("_abs")
        out.append({
            "id": q["question_id"], "group": q["question_id"], "type": q["question_type"] + ("/abs" if abs_q else ""),
            "question": q["question"], "gold": [] if abs_q else list(q["answer_session_ids"]),
            "abs": abs_q,
            "sessions": [(sid, normalize_ts(d), [(t["role"], t["content"]) for t in sess])
                         for sid, d, sess in zip(q["haystack_session_ids"], q["haystack_dates"], q["haystack_sessions"])],
        })
    return out


def load_locomo(path):
    out = []
    for c in json.load(open(path)):
        conv = c["conversation"]
        sess_nums = sorted(int(k.split("_")[1]) for k in conv if re.fullmatch(r"session_\d+", k))
        sessions = []
        for n in sess_nums:
            ts = normalize_ts(conv.get(f"session_{n}_date_time", ""))
            turns = []
            for t in conv[f"session_{n}"]:
                text = t.get("text") or t.get("blip_caption") or ""
                turns.append(("user" if t.get("speaker") == conv.get("speaker_a") else "assistant", str(text)))
            sessions.append((f"{c['sample_id']}_s{n}", ts, turns))
        for i, qa in enumerate(c["qa"]):
            nums = set()
            for tok in re.split(r"[\s;]+", " ".join(qa.get("evidence") or [])):
                m = re.match(r"^D(\d+):\d+$", tok)
                if m:
                    nums.add(int(m.group(1)))
            gold = sorted(f"{c['sample_id']}_s{n}" for n in nums)
            out.append({
                "id": f"{c['sample_id']}_{i}", "group": c["sample_id"], "type": f"cat{qa['category']}",
                "question": qa["question"], "gold": gold, "abs": not gold,
                "answer": qa.get("answer"), "sessions": sessions,
            })
    return out


def load_beam(path):
    """Supermemory BEAM 风格长程子集 → 统一 rows（P6，2026-12-26）。

    期望 JSON：数组，每条一个对话样本（字段与 BEAM/beam-dev 同形，缺字段时降级）：
      [{"id": "beam-0",
        "sessions": [{"id": "s1", "timestamp": "2024-01-01T00:00:00Z",
                      "turns": [{"role": "user", "content": "..."}]}],
        "qa": [{"question": "...", "evidence": ["s1"], "type": "long-range", "answer": "..."}]}]
    兼容别名：dialogue/conversation → sessions，messages → turns，questions → qa，
    evidence_session_ids / gold_sessions → evidence。evidence 为空 = 应弃答（abs=True）。
    """
    out = []
    data = json.load(open(path))
    for i, sample in enumerate(data):
        gid = str(sample.get("id") or sample.get("sample_id") or f"beam_{i}")
        sess_raw = (sample.get("sessions") or sample.get("conversation")
                    or sample.get("dialogue") or [])
        sessions = []
        for j, s in enumerate(sess_raw):
            sid = str(s.get("id") or s.get("session_id") or f"{gid}_s{j}")
            ts = normalize_ts(s.get("timestamp") or s.get("date") or s.get("date_time"),
                              "2024-01-01T00:00:00Z")
            turns_raw = s.get("turns") or s.get("messages") or []
            turns = []
            for t in turns_raw:
                text = t.get("content") or t.get("text") or ""
                if isinstance(text, list):  # content blocks
                    text = " ".join(str(b.get("text", "")) for b in text if isinstance(b, dict))
                turns.append((t.get("role") or "user", str(text)))
            sessions.append((sid, ts, turns))
        for k, qa in enumerate(sample.get("qa") or sample.get("questions") or []):
            raw_gold = qa.get("evidence") or qa.get("evidence_session_ids") or qa.get("gold_sessions") or []
            # 单个字符串不能 list() 拆成字符（"s1" → ['s','1']，gold 永远对不上）
            gold = [raw_gold] if isinstance(raw_gold, str) else list(raw_gold)
            gold = [str(g) for g in gold]
            out.append({
                "id": f"{gid}_{k}", "group": gid,
                "type": str(qa.get("type") or qa.get("category") or "beam"),
                "question": qa.get("question") or qa.get("q") or "",
                "gold": gold, "abs": not gold,
                "answer": qa.get("answer"), "sessions": sessions,
            })
    return out


def run(cmd, env=None):
    e = dict(os.environ)
    if env:
        e.update(env)
    return subprocess.run(cmd, capture_output=True, text=True, env=e)


def evaluate(rows, args):
    base = args.workdir
    shutil.rmtree(base, ignore_errors=True)
    os.makedirs(base, exist_ok=True)
    res = []
    cur_group = None
    root, db = f"{base}/sess", f"{base}/q.db"
    env = {"MNEMO_TIER": args.tier}
    for i, r in enumerate(rows, 1):
        if r["group"] != cur_group:
            cur_group = r["group"]
            shutil.rmtree(root, ignore_errors=True)
            os.makedirs(root)
            for sid, ts, turns in r["sessions"]:
                write_session(os.path.join(root, f"{ts.replace(':', '-')}_{uuid.uuid5(uuid.NAMESPACE_URL, sid)}.jsonl"),
                              sid, ts, turns)
            for p in (db, db + "-wal", db + "-shm"):
                if os.path.exists(p):
                    os.remove(p)
        t0 = time.time()
        need_build = not os.path.exists(db)
        if need_build:
            idx = [MNEMO, "index", "--source", "pi", "--root", root, "--db", db]
            if args.inline_max:
                idx += ["--inline-max", str(args.inline_max)]
            run(idx, env)
        if need_build and args.tier == "pro" and args.mode in ("vec", "kw+vec"):
            run([MNEMO, "init", "--tier", "pro", "--db", db], env)
            if args.embed_url:
                run([MNEMO, "model", "set", "embed_url", args.embed_url, "--db", db], env)
            if args.embed_model:
                run([MNEMO, "model", "set", "embed_model", args.embed_model, "--db", db], env)
            run([MNEMO, "vector", "build", "--db", db], env)
        if need_build and args.synth:
            run([MNEMO, "synth", "rules", "--db", db], env)
        idx_ms = (time.time() - t0) * 1000
        query = r["question"] if args.mode == "raw" or "kw" not in args.mode else keywords(r["question"])
        t0 = time.time()
        out = run([MNEMO, "recall", query, "--db", db, "--json", "--limit", str(args.k)], env)
        rec_ms = (time.time() - t0) * 1000
        hits = []
        top1_score, top1_weak, top1_conf = 0.0, False, 0.0
        try:
            o = json.loads(out.stdout)
            hs = o.get("hits") or []
            hits = [h["session_id"] for h in hs]
            # 记下 top1 的分数与 weak 标记：弃答分析要看这两列（见评测报告 §7.1）
            if hs:
                top1_score = float(hs[0].get("score") or 0)
                top1_weak = bool(hs[0].get("weak"))
                top1_conf = float(hs[0].get("confidence") or 0)
        except Exception:
            print(f"  ! parse fail on {r['id']}: {out.stdout[:120]}", file=sys.stderr)
        rank = next((j + 1 for j, s in enumerate(hits) if s in set(r["gold"])), None) if r["gold"] else None
        covered = len(set(hits) & set(r["gold"]))
        dbsz = os.path.getsize(db) if os.path.exists(db) else 0
        row = {"id": r["id"], "group": r["group"], "type": r["type"], "abs": r["abs"], "gold_n": len(r["gold"]),
               "rank": rank or 0, "covered": covered, "hits_n": len(hits),
               "idx_ms": round(idx_ms), "rec_ms": round(rec_ms), "db_kb": round(dbsz / 1024),
               # top 用 | 连接：直接写 list 时多元素行会在 CSV 里未加引号地展开，整列错位（2026-12-05 修）
               "query": query, "question": r["question"], "top": "|".join(hits[: args.k]),
               "top1_score": round(top1_score, 4), "top1_weak": top1_weak,
               "top1_conf": round(top1_conf, 4)}
        if args.diagnose and rank is None and r["gold"]:
            # 深查一次：gold 到底在不在候选池里（限 40 名），用来区分「排序」与「召回」
            out40 = run([MNEMO, "recall", query, "--db", db, "--json", "--limit", "40"], env)
            pool = []
            try:
                pool = [x["session_id"] for x in (json.loads(out40.stdout).get("hits") or [])]
            except Exception:
                pass
            rank40 = next((j + 1 for j, sid in enumerate(pool) if sid in set(r["gold"])), 0)
            exact, stemmed = gold_coverage(db, r["gold"], content_words(r["question"]))
            # 三类就够：进池但名次靠后 / 覆盖够却没进池（闸门或候选生成丢了它）/ 词面本就不匹配
            if rank40 > 0:
                cls = "beyond_k"
            elif stemmed >= 0.5:
                cls = "dropped_gate"
            else:
                cls = "semantic_gap"
            row.update({"diag": cls, "rank40": rank40, "cov_exact": exact, "cov_stem": stemmed})
        res.append(row)
        if i % 10 == 0:
            print(f"  {i}/{len(rows)} …", file=sys.stderr)
    return res


STOPDIAG = STOP


def stem(w):
    """粗略词形归并：只用于诊断里的「语义缺口 vs 词形缺口」区分，不参与检索。"""
    for suf in ("ational", "ation", "ments", "ment", "ingly", "ing", "edly", "ed", "ies", "es", "s"):
        if len(w) - len(suf) >= 4 and w.endswith(suf):
            base = w[: -len(suf)]
            return base + "y" if suf == "ies" else base
    return w


def content_words(q):
    return [w.lower() for w in re.findall(r"[A-Za-z0-9']+", q)
            if len(w) >= 3 and w.lower() not in STOPDIAG]


def gold_coverage(db, gold, terms):
    """gold 会话里出现了几成查询实词（精确 / 词形两档），用来区分「排序问题」与「语义缺口」。"""
    if not gold or not terms:
        return 0.0, 0.0
    con = sqlite3.connect(db)
    try:
        rows = con.execute(
            "select text_norm from events where session_id in (%s)" % ",".join("?" * len(gold)), list(gold)
        ).fetchall()
    finally:
        con.close()
    text = " ".join((r[0] or "") for r in rows).lower()
    exact = sum(1 for t in terms if t in text) / len(terms)
    stemmed = sum(1 for t in terms if any(v in text for v in (t, stem(t), t + "s", t + "ed", t + "ing"))) / len(terms)
    return round(exact, 2), round(stemmed, 2)


def diagnose_row(h, db, q, gold, k):
    """给一条漏召归因：无候选 / 名次超出前 k / gold 不在池里（再分语义缺口与闸门丢弃）。"""
    terms = content_words(q)
    exact, stemmed = gold_coverage(db, gold, terms)
    if h["hits_n"] == 0:
        return {"cls": "no_candidate", "rank40": 0, "exact": exact, "stemmed": stemmed}
    return {"cls": "beyond_k", "rank40": 0, "exact": exact, "stemmed": stemmed}


def summary_dict(res, k):
    """摘要的机器可读版：run-eval-ext.sh 靠它写 trend 并与上一轮比。

    与 summarize() 逐字同口径（同一套 rank/covered 字段），改一边必须改另一边。
    """
    ans = [r for r in res if not r["abs"]]
    neg = [r for r in res if r["abs"]]
    n = len(ans) or 1
    lat = sorted(r["rec_ms"] for r in res)
    return {
        "n": len(ans),
        "abs_n": len(neg),
        "hit1": sum(1 for r in ans if 0 < r["rank"] <= 1),
        "hit3": sum(1 for r in ans if 0 < r["rank"] <= 3),
        "hitk": sum(1 for r in ans if 0 < r["rank"] <= k),
        "mrr": round(sum((1.0 / r["rank"]) for r in ans if r["rank"]) / n, 4),
        "r_k": round(sum(r["covered"] / r["gold_n"] for r in ans if r["gold_n"]) / n, 4),
        "fp": sum(1 for r in neg if r["hits_n"] > 0),
        "lat_p50": round(statistics.median(lat)) if lat else 0,
        "lat_p95": round(lat[int(len(lat) * 0.95) - 1]) if lat else 0,
        "db_kb": round(statistics.median([r["db_kb"] for r in res])) if res else 0,
    }


def summarize(res, k):
    ans = [r for r in res if not r["abs"]]
    neg = [r for r in res if r["abs"]]
    by = defaultdict(list)
    for r in ans:
        by[r["type"]].append(r)

    def block(rs, name):
        n = len(rs)
        if not n:
            return f"{name:22s} n=0"
        h1 = sum(1 for r in rs if 0 < r["rank"] <= 1)
        h3 = sum(1 for r in rs if 0 < r["rank"] <= 3)
        hk = sum(1 for r in rs if 0 < r["rank"] <= k)
        mrr = sum((1.0 / r["rank"]) for r in rs if r["rank"]) / n
        cr = sum(r["covered"] / r["gold_n"] for r in rs if r["gold_n"]) / n
        return (f"{name:22s} n={n:3d}  hit@1={h1:3d}  hit@3={h3:3d}  hit@{k}={hk:3d}  "
                f"MRR={mrr:.3f}  R@{k}={cr:.3f}")

    lines = [block(ans, "ALL(有答案)")]
    for t in sorted(by):
        lines.append(block(by[t], t))
    if neg:
        fp = sum(1 for r in neg if r["hits_n"] > 0)
        lines.append(f"{'ABSTENTION(应空)':22s} n={len(neg):3d}  假阳性={fp}/{len(neg)}")
    diag = [r for r in res if r.get("diag")]
    if diag:
        from collections import Counter
        cnt = Counter(r["diag"] for r in diag)
        lines.append("漏召归因：" + " · ".join(f"{k}={v}" for k, v in cnt.most_common()))
        for cls in ("dropped_gate", "beyond_k", "semantic_gap"):
            for r in [x for x in diag if x["diag"] == cls][:3]:
                lines.append(f"  [{cls}] rank40={r['rank40']} cov={r['cov_stem']} | {r['question'][:64]}")
    lat = sorted(r["rec_ms"] for r in res)
    if lat:
        lines.append(f"延迟 召回 p50={statistics.median(lat):.0f}ms p95={lat[int(len(lat) * 0.95) - 1]:.0f}ms"
                     f" · index p50={statistics.median([r['idx_ms'] for r in res]):.0f}ms"
                     f" · 库 {statistics.median([r['db_kb'] for r in res]):.0f}KB/题")
    return "\n".join(lines)


def selftest():
    """load_beam 时间戳归一化回归：别名 date/date_time 不能原样透传。"""
    import tempfile
    sample = [{
        "id": "b0",
        "sessions": [
            {"id": "s1", "timestamp": "2024-03-04T05:06:07Z", "turns": [{"role": "user", "content": "a"}]},
            {"id": "s2", "date": "2024/03/04 (Mon) 05:06", "turns": [{"role": "user", "content": "b"}]},
            {"id": "s3", "date_time": "2024-03-04 05:06:07", "turns": [{"role": "user", "content": "c"}]},
            {"id": "s4", "turns": [{"role": "user", "content": "d"}]},
        ],
        "qa": [{"question": "q", "evidence": ["s1"]}],
    }]
    with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
        json.dump(sample, f)
        path = f.name
    try:
        rows = load_beam(path)
    finally:
        os.unlink(path)
    got = [s[1] for s in rows[0]["sessions"]]
    want = ["2024-03-04T05:06:07Z", "2024-03-04T05:06:00Z",
            "2024-03-04T05:06:07Z", "2024-01-01T00:00:00Z"]
    if got != want:
        sys.exit(f"load_beam 时间戳归一化自检失败：got={got} want={want}")
    # LoCoMo 真实样例：session_n_date_time 是「1:56 pm on 8 May, 2023」月名 + 12 小时制
    # （locomo10.json 全量 287 个时间戳都是这个写法）；认不出会整列回落同一个默认值。
    locomo = [{
        "sample_id": "c0",
        "conversation": {
            "speaker_a": "A", "speaker_b": "B",
            "session_1_date_time": "1:56 pm on 8 May, 2023",
            "session_1": [{"speaker": "A", "text": "hi"}],
            "session_2_date_time": "12:05 am on 1 January, 2024",
            "session_2": [{"speaker": "B", "text": "yo"}],
        },
        "qa": [{"question": "q", "evidence": ["D1:1"], "category": 1, "answer": "a"}],
    }]
    with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
        json.dump(locomo, f)
        path = f.name
    try:
        lrows = load_locomo(path)
    finally:
        os.unlink(path)
    lgot = [s[1] for s in lrows[0]["sessions"]]
    lwant = ["2023-05-08T13:56:00Z", "2024-01-01T00:05:00Z"]
    if lgot != lwant:
        sys.exit(f"load_locomo 时间戳归一化自检失败：got={lgot} want={lwant}")
    # 月名写法的另一种顺序（「May 8, 2023」）也不能认不出
    if normalize_ts("May 8, 2023 2:30 pm") != "2023-05-08T14:30:00Z":
        sys.exit(f"normalize_ts 月名写法自检失败：{normalize_ts('May 8, 2023 2:30 pm')}")
    # 小时紧贴字母（ISO 的 T）时 _clock 不能错位：以前 \b 锚定会从「06」起命中
    if _clock("2024-03-04T05:06:07") != (5, 6):
        sys.exit(f"_clock ISO 写法自检失败：{_clock('2024-03-04T05:06:07')}")
    if normalize_ts("2024/03/04T05:06") != "2024-03-04T05:06:00Z":
        sys.exit(f"normalize_ts 斜杠日期+T 时间自检失败：{normalize_ts('2024/03/04T05:06')}")
    print("eval-ext selftest OK")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dataset", choices=["lme", "locomo", "beam"], default="lme")
    ap.add_argument("--set", default="")
    ap.add_argument("--n", type=int, default=60)
    ap.add_argument("--type", default="")
    ap.add_argument("--group", default="", help="只跑某些 group（逗号分隔前缀）")
    ap.add_argument("--diagnose", action="store_true", help="对漏召逐条归因（多跑一次 limit=40 的查询）")
    ap.add_argument("--abs", action="store_true", help="带上弃答题（记为应 0 命中）")
    ap.add_argument("--abs-only", action="store_true", help="只跑弃答题（量假阳性）")
    ap.add_argument("--mode", default="kw", choices=["raw", "kw", "vec", "kw+vec"])
    ap.add_argument("--tier", default="base", choices=["base", "pro"])
    ap.add_argument("--synth", action="store_true", help="额外跑 synth rules")
    ap.add_argument("--embed-url", default="http://127.0.0.1:18201")
    ap.add_argument("--embed-model", default="Qwen3-Embedding-0.6B")
    ap.add_argument("--inline-max", type=int, default=0, help="索引时事件正文进 FTS 的字节上限（0 = 用 mnemo 默认）")
    ap.add_argument("--k", type=int, default=8)
    ap.add_argument("--seed", type=int, default=7)
    ap.add_argument("--workdir", default="/tmp/mnemo-eval")
    ap.add_argument("--out", default="")
    ap.add_argument("--summary-json", default="", help="把摘要写成一行 JSON（run-eval-ext.sh 用）")
    ap.add_argument("--selftest", action="store_true", help="只跑 load_beam 时间戳归一化自检")
    args = ap.parse_args()
    if args.selftest:
        selftest()
        return
    if not args.set:
        ap.error("--set 必填")

    if args.dataset == "lme":
        rows = load_lme(args.set)
    elif args.dataset == "beam":
        rows = load_beam(args.set)
    else:
        rows = load_locomo(args.set)
    if args.abs_only:
        pool = [r for r in rows if r["abs"]]
    elif args.abs:
        pool = rows
    else:
        pool = [r for r in rows if not r["abs"]]
    if args.group:
        gp = tuple(args.group.split(","))
        pool = [r for r in pool if r["group"].startswith(gp)]
        if not args.type and len(pool) > args.n:
            pool = pool[: args.n]
    if args.type:
        want = set(args.type.split(","))
        pool = [r for r in pool if r["type"] in want]
    random.seed(args.seed)
    if args.type:
        rows = pool[: args.n]
    else:
        by = defaultdict(list)
        for r in pool:
            by[r["type"]].append(r)
        per = max(1, args.n // max(1, len(by)))
        picked = []
        for t in sorted(by):
            picked += random.sample(by[t], min(per, len(by[t])))
        rows = picked[: args.n]
    rows.sort(key=lambda r: r["group"])
    print(f"评测 {len(rows)} 题 · dataset={args.dataset} mode={args.mode} tier={args.tier} synth={args.synth}", file=sys.stderr)
    res = evaluate(rows, args)
    print(f"\n== {args.dataset} {args.mode} {args.tier}{' +synth' if args.synth else ''}")
    print(summarize(res, args.k))
    if args.summary_json:
        s = summary_dict(res, args.k)
        s.update({"at": int(time.time()), "dataset": args.dataset, "mode": args.mode,
                  "tier": args.tier, "seed": args.seed, "k": args.k,
                  "set": os.path.basename(args.set)})
        with open(args.summary_json, "w") as f:
            f.write(json.dumps(s, ensure_ascii=False) + "\n")
    if args.out:
        cols = []
        for r in res:
            for c in r:
                if c not in cols:
                    cols.append(c)
        with open(args.out, "w") as f:
            f.write(",".join(cols) + "\n")
            for r in res:
                f.write(",".join(json.dumps(r.get(c, ""), ensure_ascii=False).replace(",", " ")
                                 if isinstance(r.get(c, ""), str) else str(r.get(c, "")) for c in cols) + "\n")
        print(f"逐题明细 → {args.out}")


if __name__ == "__main__":
    main()
