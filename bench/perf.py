#!/usr/bin/env python3
"""M0 #8 自测：索引峰值 RSS、MCP 空闲 CPU、recall p95。

用法：python3 bench/perf.py [--bin /tmp/mnemo-bin] [--sessions ~/.pi/agent/sessions]
会往 /tmp 建临时库，跑完即删，不动工作树里的 mnemo.db。
"""
import argparse
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time

BIN = "/tmp/mnemo-bin"


def sample_rss(proc, stop, out):
    """每 50ms 采一次 RSS（KB）。"""
    while not stop():
        try:
            rss = int(subprocess.run(["ps", "-o", "rss=", "-p", str(proc.pid)],
                                     capture_output=True, text=True).stdout.strip() or 0)
            if rss:
                out.append(rss)
        except Exception:
            pass
        time.sleep(0.05)


def cpu_seconds(pid):
    out = subprocess.run(["ps", "-o", "time=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
    try:
        parts = out.split(":")
        if len(parts) == 3:
            h, m, s = parts
            return int(h) * 3600 + int(m) * 60 + float(s)
        if len(parts) == 2:
            m, s = parts
            return int(m) * 60 + float(s)
        return float(out or 0)
    except Exception:
        return 0.0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", default=BIN)
    ap.add_argument("--sessions", default=os.path.expanduser("~/.pi/agent/sessions"))
    ap.add_argument("--idle-seconds", type=float, default=20.0)
    ap.add_argument("--repeat", type=int, default=20)
    ap.add_argument("--out", default="")
    args = ap.parse_args()

    tmp = tempfile.mkdtemp(prefix="mnemo-perf-")
    db = os.path.join(tmp, "perf.db")
    lines = []
    try:
        # 1) 全量索引峰值 RSS
        rss = []
        t0 = time.perf_counter()
        proc = subprocess.Popen([args.bin, "index", "--db", db, "--root", args.sessions],
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        sample_rss(proc, lambda: proc.poll() is not None, rss)
        proc.wait()
        elapsed = time.perf_counter() - t0
        peak = max(rss) if rss else 0
        lines.append(("全量索引耗时", f"{elapsed:.1f} s"))
        lines.append(("全量索引峰值 RSS", f"{peak/1024:.1f} MB（预算 ≤80 MB）"))

        # 2) MCP 空闲 CPU（挂着不干活，应该 ≈0）
        mcp = subprocess.Popen([args.bin, "mcp", "--db", db], stdin=subprocess.PIPE,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        mcp.stdin.write(b'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}\n')
        mcp.stdin.flush()
        time.sleep(1.0)
        c0 = cpu_seconds(mcp.pid)
        time.sleep(args.idle_seconds)
        c1 = cpu_seconds(mcp.pid)
        mcp.send_signal(signal.SIGTERM)
        mcp.wait(timeout=5)
        idle_pct = (c1 - c0) / args.idle_seconds * 100.0
        lines.append((f"MCP 空闲 CPU（{args.idle_seconds:.0f}s）", f"{idle_pct:.2f}%（预算 <0.5%）"))

        # 3) recall p95（走真实 mode 渲染）
        lats = []
        for _ in range(args.repeat):
            t = time.perf_counter()
            subprocess.run([args.bin, "recall", "沙箱", "--db", db, "--mode", "recall"],
                           capture_output=True)
            lats.append((time.perf_counter() - t) * 1000)
        lats.sort()
        lines.append((f"recall p95（{args.repeat} 次）", f"{lats[int(len(lats)*0.95)-1]:.1f} ms（预算 ≤30 ms）"))

        ok = peak / 1024 <= 80 and idle_pct < 0.5 and lats[int(len(lats)*0.95)-1] <= 30
        body = "\n".join(["## M0 #8 性能自测（`bench/perf.py`）\n", "| 指标 | 实测 |", "|---|---|"] +
                         [f"| {k} | {v} |" for k, v in lines] +
                         ["", "结论：" + ("全部达标" if ok else "**有指标超预算**")])
        print(body)
        if args.out:
            with open(args.out, "w", encoding="utf-8") as f:
                f.write(body + "\n")
        return 0 if ok else 1
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
