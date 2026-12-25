#!/usr/bin/env python3
"""库增长归因：近 N 天的召回/注入命中里，有多少来自 wf / 子代理自动化会话（只读）。

任务卡 20261217-0056 阶段 3。规矩：

  1. **只在冻结快照上跑**（老纪律）：先 `./bin/mnemo db backup --out /tmp/mnemo-snap.db`，
     再 `python3 scripts/measure-automation-share.py --db /tmp/mnemo-snap.db`。
     直接指活库会跟在线查询抢读、还会把 1.4 GB 的库整个扫一遍。
  2. 全程 `mode=ro`：脚本自己绝不开写连接（不建表、不写 meta、不落缓存）。
  3. 可重复执行：同一份快照两次运行的输出逐字相同（没有 now() 参与判据，窗口由参数给）。

"自动化会话"的定义（写死在这里，别在文档里再解释一遍）：

  sessions.harness = 'wf'  或  sessions.source_id = 'wf'  或  parent_id <> ''

也就是 wf 工作流跑出来的会话与所有子代理派生会话。人工在 pi/Claude 里打的字不算。

输出四段：命中归因、事件与体积占比、逐日增长曲线、固定格式的结论行。
"""

import argparse
import json
import os
import sqlite3
import sys
from datetime import datetime, timedelta, timezone

AUTO_WHERE = "(COALESCE(s.harness,'')='wf' OR COALESCE(s.source_id,'')='wf' OR COALESCE(s.parent_id,'')<>'')"


def open_ro(path):
    if not os.path.exists(path):
        sys.exit(f"库不存在：{path}（先跑 ./bin/mnemo db backup --out {path}）")
    # SQLite URI 里路径要百分号编码，否则路径中的 ?/# 等字符会改写 URI 参数
    from urllib.parse import quote
    uri = "file:" + quote(os.path.abspath(path), safe="/") + "?mode=ro"
    db = sqlite3.connect(uri, uri=True)
    db.row_factory = sqlite3.Row
    return db


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--db", required=True, help="冻结快照路径（只读打开）")
    ap.add_argument("--days", type=int, default=30, help="窗口天数（默认 30）")
    ap.add_argument("--as-of", default="", help="把窗口右端钉在某个时刻（YYYY-MM-DD，用于复现历史数字）")
    ap.add_argument("--json", action="store_true", help="额外吐一份机器可读的 JSON 到 stdout 末尾")
    a = ap.parse_args()

    db = open_ro(a.db)
    if a.as_of:
        # 钉在 UTC 日历日（以前不带 tz，.timestamp() 会按本地时区解 → UTC+8 上整窗口偏 -28800s）
        end = datetime.strptime(a.as_of, "%Y-%m-%d").replace(tzinfo=timezone.utc)
    else:
        # 快照本身的最后一条事件当右端：这样"同一份快照两次跑"逐字一致
        row = db.execute("SELECT MAX(ts) t FROM events").fetchone()
        end = datetime.fromtimestamp((row["t"] or 0) / 1000, tz=timezone.utc)
    since_ms = int((end - timedelta(days=a.days)).timestamp() * 1000)
    end_ms = int(end.timestamp() * 1000)
    print(f"库：{a.db}　窗口：近 {a.days} 天（截至 {end:%Y-%m-%d}）")

    # ── 1. 命中归因：query_log.picked_ids 里的会话，多少个是自动化会话 ──
    # picked_ids 是逗号分隔的会话 id（笔记是 note:<id>，页/文档同理），带 ':' 的不是会话。
    hits = {}   # sid -> 命中次数
    for r in db.execute(
        "SELECT picked_ids FROM query_log "
        "WHERE mode IN ('inject','recall') AND result_n > 0 AND ts BETWEEN ?1 AND ?2",
        (since_ms, end_ms),
    ):
        for sid in (r["picked_ids"] or "").split(","):
            sid = sid.strip()
            if not sid or ":" in sid:
                continue
            hits[sid] = hits.get(sid, 0) + 1
    total_hit = sum(hits.values())
    auto_hit = 0
    auto_sessions = set()
    for sid, n in hits.items():
        row = db.execute(f"SELECT 1 FROM sessions s WHERE (s.id=?1 OR s.id LIKE ?1||'-%') AND {AUTO_WHERE}",
                         (sid,)).fetchone()
        if row:
            auto_hit += n
            auto_sessions.add(sid)
    print(f"\n1) 命中归因（被召回/注入命中过的会话）")
    print(f"   命中总次数 {total_hit} · 来自自动化会话 {auto_hit}（{pct(auto_hit, total_hit)}）")
    print(f"   涉及会话 {len(hits)} 个 · 其中自动化 {len(auto_sessions)} 个")
    zr = db.execute("SELECT COUNT(*) n FROM query_log "
                    "WHERE mode IN ('inject','recall') AND result_n = 0 AND ts BETWEEN ?1 AND ?2",
                    (since_ms, end_ms)).fetchone()
    sk = db.execute("SELECT COUNT(*) n FROM query_log "
                    "WHERE mode = 'inject_skip' AND ts BETWEEN ?1 AND ?2", (since_ms, end_ms)).fetchone()
    print(f"   同期零命中查询 {zr['n']} 次 · 被预过滤拦下（未发查询）{sk['n']} 条")

    # ── 2. 事件与体积占比 ──
    ev = db.execute(
        f"SELECT CASE WHEN {AUTO_WHERE} THEN 'auto' ELSE 'human' END k, COUNT(*) n, "
        "COALESCE(SUM(LENGTH(COALESCE(e.text,''))),0) b "
        "FROM events e JOIN sessions s ON s.id = e.session_id "
        "WHERE e.ts BETWEEN ?1 AND ?2 GROUP BY k", (since_ms, end_ms)).fetchall()
    evmap = {x["k"]: x for x in ev}
    ev_auto, ev_human = evmap.get("auto"), evmap.get("human")

    def n(x, k):
        return x[k] if x else 0

    tot_ev = n(ev_auto, "n") + n(ev_human, "n")
    tot_b = n(ev_auto, "b") + n(ev_human, "b")
    print(f"\n2) 事件与体积占比（窗口内入库）")
    print(f"   事件：自动化 {n(ev_auto,'n')} / 人工 {n(ev_human,'n')} → 自动化占 {pct(n(ev_auto,'n'), tot_ev)}")
    print(f"   内联文本字节：自动化 {mb(n(ev_auto,'b'))} / 人工 {mb(n(ev_human,'b'))} → 自动化占 {pct(n(ev_auto,'b'), tot_b)}")
    # 外置 blob 才是体积大头（events.text 只是内联部分）
    bl = db.execute(
        f"SELECT CASE WHEN {AUTO_WHERE} THEN 'auto' ELSE 'human' END k, COUNT(*) n, "
        "COALESCE(SUM(LENGTH(b.data)),0) b FROM event_blobs b "
        "JOIN events e ON e.id = b.event_id JOIN sessions s ON s.id = e.session_id "
        "WHERE e.ts BETWEEN ?1 AND ?2 GROUP BY k", (since_ms, end_ms)).fetchall() if has_table(db, "event_blobs") else []
    blmap = {x["k"]: x for x in bl}
    bl_auto, bl_human = blmap.get("auto"), blmap.get("human")

    def m(x, k):
        return x[k] if x else 0

    tot_bl = m(bl_auto, "b") + m(bl_human, "b")
    if tot_bl:
        print(f"   外置 blob：自动化 {mb(m(bl_auto,'b'))} / 人工 {mb(m(bl_human,'b'))} → 自动化占 {pct(m(bl_auto,'b'), tot_bl)}")

    # ── 3. 逐日增长曲线（自动化 vs 人工）──
    # 逐日标签用 UTC：窗口右端是 UTC，两边用同一把尺；localtime 在 UTC+8 会把 00:00~08:00 的事件挪到前一天，与截止日口径错开。
    print(f"\n3) 逐日入库事件数（自动化 / 人工，UTC 日）")
    daily = db.execute(
        f"SELECT date(e.ts/1000,'unixepoch','utc') d, "
        f"SUM(CASE WHEN {AUTO_WHERE} THEN 1 ELSE 0 END) auto, "
        "SUM(CASE WHEN " + AUTO_WHERE + " THEN 0 ELSE 1 END) human "
        "FROM events e JOIN sessions s ON s.id = e.session_id "
        "WHERE e.ts BETWEEN ?1 AND ?2 GROUP BY d ORDER BY d", (since_ms, end_ms)).fetchall()
    for x in daily:
        bar = "#" * min(60, int(60 * x["auto"] / max(1, max(y["auto"] for y in daily))))
        print(f"   {x['d']}  {x['auto']:6d} {x['human']:6d}  {bar}")

    # ── 4. 固定格式结论行 ──
    share = pct(m(bl_auto, "b") + n(ev_auto, "b"), m(bl_auto, "b") + n(ev_auto, "b") + m(bl_human, "b") + n(ev_human, "b"))
    print("\n" + "=" * 68)
    print(f"结论：命中来自自动化会话 {auto_hit}/{total_hit} · 自动化事件占比 {pct(n(ev_auto,'n'), tot_ev)} · 自动化字节占比 {share}")
    print("=" * 68)
    if a.json:
        print(json.dumps({
            "db": a.db, "days": a.days, "as_of": f"{end:%Y-%m-%d}",
            "hit_total": total_hit, "hit_auto": auto_hit,
            "zero_hit_queries": zr["n"], "probe_skipped": sk["n"],
            "events_auto": n(ev_auto, "n"), "events_human": n(ev_human, "n"),
            "bytes_auto": m(bl_auto, "b") + n(ev_auto, "b"),
            "bytes_human": m(bl_human, "b") + n(ev_human, "b"),
        }, ensure_ascii=False))
    db.close()


def has_table(db, name):
    return db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?1", (name,)).fetchone() is not None


def pct(a, b):
    return f"{100.0 * a / b:.1f}%" if b else "—"


def mb(b):
    return f"{b/1048576:.1f} MB"


if __name__ == "__main__":
    main()
