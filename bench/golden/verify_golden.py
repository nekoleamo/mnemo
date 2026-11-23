#!/usr/bin/env python3
"""人工基线自检：会话 id 是否真实存在、slice 是否真出自该会话、字段是否齐。

用法：python3 bench/golden/verify_golden.py [--sessions DIR]
只读本机会话目录，不改任何文件。
"""
import argparse
import glob
import json
import os
import re
import sys

KINDS_Q = {"cjk2", "error", "paraphrase"}
KINDS_S = {"decision", "gotcha", "rejected", "long-output", "negative"}
VERDICTS = {"命中", "部分", "未命中"}


def session_files(root):
    """把会话 uuid 与笔记名映射到文件路径。"""
    idx = {}
    for p in glob.glob(os.path.join(root, "**", "*.jsonl"), recursive=True):
        base = os.path.basename(p)[: -len(".jsonl")]
        idx[base] = p
        m = re.search(r"([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$", base)
        if m:
            idx.setdefault(m.group(1), p)
    return idx


def load_jsonl(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


def squash(s):
    return re.sub(r"\s+", "", s)


def session_text(path):
    """只取消息正文（text 片段），拼成一个字符串用于 slice 归属校验。"""
    buf = []
    with open(path, encoding="utf-8", errors="replace") as f:
        for line in f:
            try:
                o = json.loads(line)
            except Exception:
                continue
            msg = o.get("message") or o
            c = msg.get("content")
            if isinstance(c, list):
                c = " ".join(x.get("text", "") for x in c if isinstance(x, dict) and x.get("type") == "text")
            if isinstance(c, str) and c:
                buf.append(c)
    return squash(" ".join(buf))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--sessions", default=os.path.expanduser("~/.pi/agent/sessions"))
    args = ap.parse_args()

    here = os.path.dirname(os.path.abspath(__file__))
    idx = session_files(args.sessions)
    bad = 0

    qs = load_jsonl(os.path.join(here, "queries.jsonl"))
    if len(qs) < 30:
        print(f"FAIL queries.jsonl 只有 {len(qs)} 条，要求 30")
        bad += 1
    for q in qs:
        if set(q) < {"q", "kind", "expect_session", "verdict"}:
            print(f"FAIL 字段缺失: {q}")
            bad += 1
        if q["kind"] not in KINDS_Q:
            print(f"FAIL kind 非法: {q['kind']}")
            bad += 1
        if q["verdict"] not in VERDICTS:
            print(f"FAIL verdict 非法: {q['verdict']}")
            bad += 1
        sid = q.get("expect_session")
        if sid and sid.startswith("01") and sid not in idx:
            print(f"FAIL 会话不存在: {sid} ({q['q']})")
            bad += 1

    ss = load_jsonl(os.path.join(here, "slices.jsonl"))
    if len(ss) < 40:
        print(f"FAIL slices.jsonl 只有 {len(ss)} 条，要求 40")
        bad += 1
    for s in ss:
        if s["kind"] not in KINDS_S:
            print(f"FAIL kind 非法: {s['kind']}")
            bad += 1
        sid = s["session"]
        if sid not in idx:
            print(f"FAIL 会话不存在: {sid}")
            bad += 1
            continue
        if not 1 <= len(s["expect_facts"]) <= 3 and s["expect_facts"]:
            print(f"FAIL expect_facts 应为 1~3 条或空: {sid}")
            bad += 1
        if squash(s["slice"]) not in session_text(idx[sid]):
            print(f"FAIL slice 不在原文里: {s['id']} {sid}")
            bad += 1

    facts = sum(len(s["expect_facts"]) for s in ss)
    print(f"queries={len(qs)} slices={len(ss)} facts={facts} 空事实切片={sum(1 for s in ss if not s['expect_facts'])}")
    print("OK" if bad == 0 else f"FAIL {bad} 处")
    return 0 if bad == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
