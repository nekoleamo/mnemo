#!/usr/bin/env python3
"""gen-en-set.py — 造一套**英文**评测集（英文提问 → 会话真值）。

为什么要它：仓库里的六套集全是中文提问（needles 的 title 类也是中文标题），
"英文记忆能不能召回"一直没有数字。而本机语料里英文正文占多数（en-only 46 会话 /
en-heavy 336），双语支持不能只靠 xling 的 69 条交叉语言题。

做法（与 `mnemo synth export` 同一条离线批处理通道，运行时零模型）：
  1. 从库里挑 N 个"像样"的会话（≥10 条事件、未被排除、标题或内容可辨识）；
  2. 组装画像（标题 + 项目 + 涉及文件 + 首尾片段）；
  3. 免费通道生成 1 条**英文**提问（"用户日后会怎么问"）；
  4. 写出带 `expect_session` 的 JSONL（kind=en），给 `mnemo bench eval/verify` 用。

产物**不入库**（`.gitignore` 排除 `bench/golden/*.jsonl`）：真值是本机会话 id。

用法：
  python3 scripts/gen-en-set.py --db ./mnemo.db --out bench/golden/en-80.jsonl --n 80
"""
import argparse
import json
import os
import sqlite3
import subprocess
import sys
import tempfile

BATCH = os.environ.get("FREE_BATCH") or ""
if not BATCH:
    sys.exit("需要 FREE_BATCH 指向批处理入口（读 JSONL 的 payload、写 out），形如 `FREE_BATCH=/path/to/batch.py`，见 bench/bench.conf")

PROMPT = """You write search queries. Below is a profile of one developer session (title, project, files, snippets).

Write ONE English question the user would type months later to find this session again.
- natural, specific, 8~20 words, one line, no quotes, no numbering
- mention what was done or decided (not "this session")
- do not copy the title verbatim; rewrite it the way someone remembers it

{text}
"""


def load_excludes(path):
    out = []
    if not path or not os.path.exists(path):
        return out
    for line in open(path, encoding="utf-8"):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        out.append(line.split()[0].lower())
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", default=os.path.expanduser("~/.mnemo/mnemo.db"))
    ap.add_argument("--out", default="bench/golden/en-80.jsonl")
    ap.add_argument("--n", type=int, default=80)
    ap.add_argument("--smoke", action="store_true", help="冒烟：允许少于 10 条（只看通道通不通）")
    ap.add_argument("--exclude-ids-from", default="", help="跳过这些会话（给样本外验证用：排除已进 en-80 的会话）")
    ap.add_argument("--facts", action="store_true", help="额外生成一条**逐字事实**（expect_facts，给 bench inject 用）")
    ap.add_argument("--fact-model", default=os.environ.get("FACT_MODEL", "aiping/Spark-X2.6-4B"),
                    help="事实抽取用另一个模型（与生成问句的模型错开，避免同源）")
    ap.add_argument("--exclude-file", default="bench/golden/exclude-sessions.txt")
    ap.add_argument("--model", default=os.environ.get("GEN_MODEL", "aiping/GLM-4.7-Flash"),
                    help="默认走免费档 aiping/GLM-4.7-Flash（0 元 / 0.84 s，中英都干净）；备选 GLM-4-9B-0414（1.26 s）、Spark-X2.6-4B（1.6 s，但指令跟随弱）")
    ap.add_argument("--concurrency", type=int, default=8)
    ap.add_argument("--keep-tmp", action="store_true")
    ap.add_argument("--prompt-file", default="", help="自定义提示词（默认是\"英文提问\"；给索引侧用关键词式提示词）")
    ap.add_argument("--import-jsonl", default="", help="额外写一份批处理产出（给 mnemo synth import 用）")
    args = ap.parse_args()

    excludes = load_excludes(args.exclude_file)
    db = sqlite3.connect("file:" + __import__("urllib.parse").parse.quote(os.path.abspath(args.db), safe="/") + "?mode=ro", uri=True)
    # 截断是**按字节**做的（为了不拖整段文本进内存），可能切在 UTF-8 中间：
    # 用 replace 兜底，别让一条被截坏的片段废掉整个生成器。
    db.text_factory = lambda b: b.decode("utf-8", "replace")
    rows = db.execute(
        """
        SELECT s.id, COALESCE(s.title,''), COALESCE(s.project,''),
               (SELECT COUNT(*) FROM events e WHERE e.session_id=s.id)
        FROM sessions s
        WHERE s.deleted_at IS NULL
          AND (SELECT COUNT(*) FROM events e WHERE e.session_id=s.id) >= 10
        ORDER BY s.started_at DESC
        """
    ).fetchall()
    skip_ids = set()
    if args.exclude_ids_from and os.path.exists(args.exclude_ids_from):
        for line in open(args.exclude_ids_from, encoding="utf-8"):
            line = line.strip()
            if line:
                skip_ids.add(json.loads(line)["expect_session"])
    picked = []
    for sid, title, project, n in rows:
        if sid in skip_ids:
            continue
        low = sid.lower()
        if any(low.startswith(e) for e in excludes):
            continue
        if not title.strip():
            continue
        picked.append((sid, title, project, n))
        if len(picked) >= args.n:
            break
    if len(picked) < 10 and not args.smoke:
        sys.exit(f"可用会话只有 {len(picked)} 个（<10），先 index 更多语料")
    print(f"挑出 {len(picked)} 个会话", file=sys.stderr)

    def profile(sid, title, project, n):
        parts = [f"Title: {title[:160]}", f"Project: {os.path.basename(project) or project}"]
        files = [r[0] for r in db.execute(
            "SELECT DISTINCT path FROM events WHERE session_id=? AND path IS NOT NULL AND path<>'' LIMIT 5", (sid,))]
        if files:
            parts.append("Files: " + ", ".join(os.path.basename(f) for f in files))
        for order in ("ASC", "DESC"):
            r = db.execute(
                f"SELECT CAST(substr(CAST(text AS BLOB),1,240) AS TEXT) FROM events WHERE session_id=? AND role='assistant' AND kind='turn' ORDER BY turn_idx {order} LIMIT 1",
                (sid,)).fetchone()
            if r and r[0] and r[0].strip():
                parts.append("Excerpt: " + " ".join(r[0].split())[:240])
        return "\n".join(parts)

    tmp = tempfile.mkdtemp(prefix="en-set-")
    in_path = os.path.join(tmp, "in.jsonl")
    out_path = os.path.join(tmp, "out.jsonl")
    with open(in_path, "w", encoding="utf-8") as f:
        for sid, title, project, n in picked:
            # session_id 必须带上：`--import-jsonl` 之后要直接喂给 `mnemo synth import`
            # （它按 i 对位回 session_id 写库；少了这一列就是 FOREIGN KEY 失败）。
            f.write(json.dumps({"session_id": sid, "payload": profile(sid, title, project, n)},
                               ensure_ascii=False) + "\n")

    prompt = PROMPT
    if args.prompt_file:
        prompt = open(args.prompt_file, encoding="utf-8").read()
    subprocess.run(
        [sys.executable, BATCH, "--in", in_path, "--field", "payload",
         "--prompt", prompt, "--out", out_path, "--model", args.model,
         "--concurrency", str(args.concurrency)],
        check=True,
    )
    if args.import_jsonl:
        # 原样搬批处理入口的产出（i 对位 + out），给 `mnemo synth import --outs` 用
        with open(args.import_jsonl, "w", encoding="utf-8") as dst, open(out_path, encoding="utf-8") as src:
            for line in src:
                if line.strip():
                    dst.write(line if line.endswith("\n") else line + "\n")

    outs = {}
    for line in open(out_path, encoding="utf-8"):
        line = line.strip()
        if not line:
            continue
        o = json.loads(line)
        if o.get("ok") and o.get("out", "").strip():
            outs[o["i"]] = o["out"].strip().splitlines()[0]

    facts = {}
    if args.facts:
        FACT_PROMPT = (
            "Below is the closing excerpt of one developer session.\n"
            "Copy ONE short phrase (5~12 words) **verbatim** from it that states the key conclusion.\n"
            "One line, no quotes, no explanation. The phrase must appear character-for-character.\n\n{text}"
        )
        f_in = os.path.join(tmp, "fact-in.jsonl")
        f_out = os.path.join(tmp, "fact-out.jsonl")
        with open(f_in, "w", encoding="utf-8") as f:
            for sid, title, project, n in picked:
                r = db.execute(
                    "SELECT CAST(substr(CAST(text AS BLOB),1,300) AS TEXT) FROM events "
                    "WHERE session_id=? AND role='assistant' AND kind='turn' ORDER BY turn_idx DESC LIMIT 1",
                    (sid,)).fetchone()
                f.write(json.dumps({"payload": (r[0] if r and r[0] else "")}, ensure_ascii=False) + "\n")
        subprocess.run(
            [sys.executable, BATCH, "--in", f_in, "--field", "payload", "--prompt", FACT_PROMPT,
             "--out", f_out, "--model", args.fact_model, "--concurrency", str(args.concurrency)],
            check=True,
        )
        for line in open(f_out, encoding="utf-8"):
            line = line.strip()
            if not line:
                continue
            o = json.loads(line)
            if o.get("ok") and o.get("out", "").strip():
                facts[o["i"]] = o["out"].strip().splitlines()[0].strip().strip('"“”「」')

    written = 0
    with open(args.out, "w", encoding="utf-8") as f:
        for i, (sid, title, project, n) in enumerate(picked):
            q = outs.get(i, "").strip().strip('"“”「」')
            if len(q.split()) < 4:
                continue
            rec = {
                "q": q, "kind": "en", "expect_session": sid,
                "source": "title-en", "note": title[:80],
            }
            if facts.get(i):
                rec["expect_facts"] = [facts[i]]
            f.write(json.dumps(rec, ensure_ascii=False) + "\n")
            written += 1
    print(f"写出 {written}/{len(picked)} 条 → {args.out}", file=sys.stderr)
    if not args.keep_tmp:
        for p in (in_path, out_path):
            try:
                os.remove(p)
            except OSError:
                pass
        try:
            os.rmdir(tmp)
        except OSError:
            pass


if __name__ == "__main__":
    main()
