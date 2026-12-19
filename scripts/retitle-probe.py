#!/usr/bin/env python3
"""只读探测：统计库内有多少会话标题被 ProbeSkipReason 判为机器形状。

判据只认 Go 的 ProbeSkipReason 那份：把标题导出成 sqlite3 风格的 JSON，交给
`mnemo inject --filter-file`（复量入口，不读库、不记账）逐行判原因码；
统计口径与回填对齐：task_template 里只保留 Task:/task: 强模板，
「你是/请在/请把/请按/## 」属人类标题不计入 machine_titles（同 store.TitleShapeSkip）。
不写库、不建库，可直接跑在 `mnemo db backup` 的冻结快照上。

用法：
  python3 scripts/retitle-probe.py --db /tmp/mnemo-snap.db [--bin ./bin/mnemo] [--sample 20]

`--bin` 仅限可信二进制（会被直接执行）。
"""
import argparse
import json
import os
import sqlite3
import subprocess
import sys
import tempfile
import urllib.parse


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", required=True)
    ap.add_argument("--bin", default=os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "bin", "mnemo"))
    ap.add_argument("--sample", type=int, default=10, help="打印多少条机器形状样例")
    ap.add_argument("--json", action="store_true", help="输出 JSON（供存档/对比）")
    args = ap.parse_args()

    abs_db = os.path.abspath(args.db)
    uri = "file:" + urllib.parse.quote(abs_db) + "?mode=ro"
    db = sqlite3.connect(uri, uri=True)
    db.execute("PRAGMA query_only=ON")
    db.text_factory = lambda b: b.decode("utf-8", "ignore")
    rows = db.execute(
        "SELECT id, title FROM sessions WHERE deleted_at IS NULL AND title IS NOT NULL AND title <> '' ORDER BY id"
    ).fetchall()
    db.close()
    if not rows:
        print("库里没有标题", file=sys.stderr)
        return 1

    with tempfile.TemporaryDirectory(prefix="retitle-probe-") as tmpdir:
        tmp = os.path.join(tmpdir, "titles.json")
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump([{"q": t} for _, t in rows], f, ensure_ascii=False)
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": os.environ.get("HOME", tempfile.gettempdir()),
            "MNEMO_FEEDBACK": "0",
            "MNEMO_MAINT": "0",
            "MNEMO_AUTODETECT": "0",
        }
        p = subprocess.run(
            [args.bin, "inject", "--filter-file", tmp, "--db", os.path.join(tmpdir, "none.db")],
            capture_output=True, text=True, env=env,
        )
    if p.returncode != 0:
        print(p.stderr or p.stdout, file=sys.stderr)
        return p.returncode

    hits = []
    for line in p.stdout.splitlines():
        if line.startswith("//"):
            continue
        parts = line.split("\t", 2)
        if len(parts) < 2:
            continue
        idx = int(parts[0]) - 1
        reason = parts[1]
        if reason and 0 <= idx < len(rows):
            sid, title = rows[idx]
            # 与回填口径对齐：是/请在/请把/请按/## 不是机器模板，Task:/task: 才是。
            if reason == "task_template" and not title.strip().startswith(("Task:", "task:")):
                continue
            hits.append({"id": sid, "title": title, "reason": reason})

    by = {}
    for h in hits:
        by[h["reason"]] = by.get(h["reason"], 0) + 1
    out = {
        "db": args.db,
        "titles_total": len(rows),
        "machine_titles": len(hits),
        "machine_pct": round(100.0 * len(hits) / len(rows), 1),
        "by_reason": by,
        "samples": hits[: args.sample],
    }
    if args.json:
        print(json.dumps(out, ensure_ascii=False, indent=1))
    else:
        print(f"标题总数 {len(rows)} · 机器形状 {len(hits)} ({out['machine_pct']}%) · 按原因 {by}")
        for h in hits[: args.sample]:
            print(f"  {h['reason']:<14} {h['id'][:8]}  {h['title'][:70]}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
