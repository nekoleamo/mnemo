#!/usr/bin/env python3
"""gen-en-facts.py — 造一份**不偏向「末尾消息首行」**的逐字事实集（给 bench inject 用）。

为什么需要它（2026-11-27）：
  `bench/golden/en-holdout.jsonl` 里的 `expect_facts` 是 `gen-en-set.py --facts` 生成的，
  它的抽事实提示词是「Below is the closing excerpt …」——**只喂最后一条 assistant 消息的开头
  300 字节**，并要求逐字抄一句。而卡片结论段改之前取的恰好就是"末尾消息首行"。
  于是这个指标对该字段的任何改动都是**循环论证**：把结论段换成"带结论标记的句子"后，
  事实命中 33/60 → 5/60，但新指标测不出"读起来更像结论"，只测出"不再逐字复制老位置"。

  这一份换三件事，让指标能公平比较两种抽法：
   1. 输入是**整个会话的骨架**（标题 + 末尾 3 条 assistant 回复各 600 字节），不是单一位置；
   2. 提示词明确要求抄"决定了什么/结论是什么"，并**排除状态回执**（"已推送/0 项变更"）；
   3. 换模型（默认 aiping/GLM-4.9B 系以外的一个），与 en-holdout 的抽取模型错开。

用法：
  python3 scripts/gen-en-facts.py --db ./mnemo.db \
      --from bench/golden/en-holdout.jsonl --out bench/golden/en-facts-v2.jsonl
  # 逐字校验：抄出来的短语必须真出现在该会话的某个 assistant 回复里，否则丢掉这条
"""

import argparse
import difflib
import json
import os
import re
import sqlite3
import subprocess
import sys
import tempfile

BATCH = os.path.expanduser("~/.pi/agent/local/batch.py")

FACT_PROMPT_NUMBERED = (
    "Below are numbered sentences from the tail of one developer session (title given first).\n"
    "Pick the ONE sentence that states **what was decided or concluded** — the durable answer, "
    "not the process and not a status report (\"pushed to NAS\", \"committed\", \"0 files changed\").\n"
    "Reply with ONLY the sentence number (e.g. 7). No words, no punctuation.\n\n{text}"
)

FACT_PROMPT = (
    "Below is the tail of one developer session: a title and the last three assistant replies.\n"
    "Pick ONE short phrase (6~18 words) that states **what was decided or concluded** — the "
    "durable answer, not the process.\n"
    "Rules:\n"
    "- Copy it VERBATIM (character-for-character) from the text, in the language it was written;\n"
    "- Do NOT pick status reports (\"pushed to NAS\", \"committed and pushed\", \"0 files changed\", "
    "\"done\"), file lists, command lines, or anything that is only true at that moment;\n"
    "- Prefer the sentence that answers \"what did we settle / why\";\n"
    "- Output one line, no quotes, no explanation.\n\n{text}"
)


def snap_to_source(fact, msgs, min_ratio=0.35):
    """模型会改写（甚至翻译），而事实必须是逐字的：把它的结论**吸附**回原文里最像的那一句。

    为什么不用“逐字抄”硬要求：实测 60 条里只有 1 条真逐字（模型天然会改写/翻译），
    硬要求等于把指标建在“模型听不听话”上。吸附之后：位置由模型判（不受“末尾首行”偏置），
    文本由原文提供（逐字、可算命中）。
    """
    sents = []
    for m in msgs:
        for ln in m.split("\n"):
            ln = ln.strip().lstrip("-*#> ").strip()
            if len(ln) < 10 or ln.startswith("|") or ln.startswith("```"):
                continue
            for p in re.split(r"(?<=[。！？；;])\s*", ln):
                p = p.strip()
                if 10 <= len(p) <= 160:
                    sents.append(p)
    if not sents:
        return ""
    best, best_r = "", 0.0
    for s in sents:
        r = difflib.SequenceMatcher(None, fact, s).ratio()
        if r > best_r:
            best, best_r = s, r
    return best if best_r >= min_ratio else ""


def candidate_sentences(msgs, limit=40):
    """把尾部回复切成编号候选句（去表格/代码/标题；太短太长都不要）。"""
    out, seen = [], set()
    for m in msgs:
        in_fence = False
        for ln in m.split("\n"):
            t = ln.strip()
            if t.startswith("```"):
                in_fence = not in_fence
                continue
            if in_fence or not t or t.startswith("|") or t.startswith("#"):
                continue
            t = t.lstrip("-*#> ").strip()
            for p in re.split(r"(?<=[。！？；;])\s*", t):
                p = p.strip()
                if not (12 <= len(p) <= 160) or p in seen:
                    continue
                seen.add(p)
                out.append(p)
                if len(out) >= limit:
                    return out
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", default=os.path.expanduser("~/.mnemo/mnemo.db"))
    ap.add_argument("--from", dest="src", default="bench/golden/en-holdout.jsonl",
                    help="只复用它的查询与 expect_session（问题不变，只重造事实）")
    ap.add_argument("--out", default="bench/golden/en-facts-v2.jsonl")
    ap.add_argument("--merge-from", default="", help="已有事实集：按 (query, expect_session) 复用，不重复生成")
    ap.add_argument("--mode", default="numbered", choices=["numbered", "copy"],
                    help="numbered（默认）：把候选句编号，只让模型回编号 —— 比让它逐字抄稳得多；"
                         "copy：老口径，让它抄 phrase 再吸附回原文")
    ap.add_argument("--model", default="aiping/Qwen3.5-Flash",
                    help="抽事实的模型（与生成问句/旧事实的模型错开即可）")
    ap.add_argument("--concurrency", type=int, default=8)
    args = ap.parse_args()

    db = sqlite3.connect("file:" + __import__("urllib.parse").parse.quote(os.path.abspath(args.db), safe="/") + "?mode=ro", uri=True)
    db.text_factory = lambda b: b.decode("utf-8", "replace")
    rows = [json.loads(l) for l in open(args.src, encoding="utf-8") if l.strip()]

    merged = []
    if args.merge_from:
        for line in open(args.merge_from, encoding="utf-8"):
            line = line.strip()
            if line:
                merged.append(json.loads(line))
    done = {(m.get("q"), m.get("expect_session")) for m in merged}

    payloads, keep = [], []
    for r in rows:
        if (r.get("q"), r.get("expect_session")) in done:
            continue
        sid = r.get("expect_session")
        if not sid:
            continue
        title = (db.execute("SELECT COALESCE(title,'') FROM sessions WHERE id=?", (sid,)).fetchone() or [""])[0]
        msgs = [t for (t,) in db.execute(
            "SELECT CAST(substr(CAST(text AS BLOB),1,600) AS TEXT) FROM events "
            "WHERE session_id=? AND role='assistant' AND kind='turn' ORDER BY turn_idx DESC LIMIT 3",
            (sid,)).fetchall()]
        if not msgs:
            continue
        if args.mode == "numbered":
            cands = candidate_sentences(msgs)
            if not cands:
                continue
            body = f"Title: {title}\n\n" + "\n".join(f"{i + 1}. {c}" for i, c in enumerate(cands))
            payloads.append({"payload": FACT_PROMPT_NUMBERED.replace("{text}", body)})
            keep.append((r, sid, msgs, cands))
        else:
            payload = f"Title: {title}\n\n" + "\n\n---\n\n".join(msgs)
            payloads.append({"payload": FACT_PROMPT.replace("{text}", payload)})
            keep.append((r, sid, msgs, None))

    tmp = tempfile.mkdtemp(prefix="mnemo-facts-")
    fin = os.path.join(tmp, "in.jsonl")
    fout = os.path.join(tmp, "out.jsonl")
    with open(fin, "w", encoding="utf-8") as f:
        for p in payloads:
            f.write(json.dumps(p, ensure_ascii=False) + "\n")
    subprocess.run([sys.executable, BATCH, "--in", fin, "--field", "payload",
                    "--prompt", "{text}", "--out", fout, "--model", args.model,
                    "--concurrency", str(args.concurrency)], check=True)
    outs = {}
    for line in open(fout, encoding="utf-8"):
        o = json.loads(line)
        if o.get("ok") and o.get("out", "").strip():
            outs[o["i"]] = o["out"].strip().splitlines()[0]

    written, dropped = 0, 0
    with open(args.out, "w", encoding="utf-8") as f:
        for m in merged:
            f.write(json.dumps(m, ensure_ascii=False) + "\n")
            written += 1
        for i, (r, sid, msgs, cands) in enumerate(keep):
            raw = outs.get(i, "").strip()
            if args.mode == "numbered":
                num = re.findall(r"\d+", raw)
                fact = cands[int(num[0]) - 1] if num and 1 <= int(num[0]) <= len(cands) else ""
            else:
                raw = raw.strip('"').strip("`")
                raw = re.sub(r"^\s*[-*]\s*", "", raw)
                fact = snap_to_source(raw, msgs)
            if not fact:
                dropped += 1
                continue
            rec = dict(r)
            rec.pop("expect_facts", None)
            rec["expect_facts"] = [fact]
            rec["facts_from"] = "tail-3-snapped-v2"
            f.write(json.dumps(rec, ensure_ascii=False) + "\n")
            written += 1
    print(f"写出 {written} 条（丢弃 {dropped} 条：吸附不到原文句子）→ {args.out}", file=sys.stderr)


if __name__ == "__main__":
    main()
