#!/usr/bin/env bash
# Claude Code 的 hook 适配器（官方协议：事件 JSON 从 stdin 进来，字段含 session_id / cwd /
# transcript_path / hook_event_name，UserPromptSubmit 事件还带 prompt）。
#
# 挂法（~/.claude/settings.json）：
#   {
#     "hooks": {
#       "UserPromptSubmit": [{"hooks": [{"type": "command",
#         "command": "<本仓库绝对路径>/scripts/hooks/claude-code.sh"}]}],
#       "PostToolUse": [{"matcher": "Bash|Read|Edit|Write",
#         "hooks": [{"type": "command",
#         "command": "<本仓库绝对路径>/scripts/hooks/claude-code.sh"}]}]
#     }
#   }
#
# 注：不必手抄这段 —— `mnemo setup` 会把 UserPromptSubmit 钩子写进 settings.json（绝对路径），
# 这里只给想自己挂的人一个参照。
#
# 设计取舍：
#   - **不重写 transcript 解析**：mnemo 已经有 claude adapter（`mnemo index --source claude` 读
#     ~/.claude/projects/*.jsonl），hook 只补"这一刻的增量"——尤其是工具调用与退出码，
#     这两样在 JSONL 里要等落盘才看得到。
#   - hook 必须极快且**永不失败**：Claude Code 会把非零退出当成 hook 错误。所以所有失败都吞掉，
#     单次限制 2 秒（mnemo ingest 是本地 SQLite 写，几十毫秒）。
#   - hook 拿不到 assistant 的完整回答，所以这里只写 user/tool 事件；回答靠 index 时的 adapter 补。
set -uo pipefail

BIN="${MNEMO_BIN:-$HOME/.local/bin/mnemo}"
DB="${MNEMO_DB:-$HOME/.mnemo/mnemo.db}"
SRC="${MNEMO_SOURCE:-claude}"

payload="$(cat)" || exit 0
[ -n "${payload// }" ] || exit 0

if [ ! -x "$BIN" ]; then exit 0; fi   # 没装就当没这回事

line=$(PAYLOAD="$payload" python3 - <<'PY' 2>/dev/null
import json, os, time
try:
    d = json.loads(os.environ["PAYLOAD"])
except Exception:
    raise SystemExit(0)
ev = d.get("hook_event_name") or ""
sid = d.get("session_id") or ""
cwd = d.get("cwd") or os.getcwd()
out = {"session_id": sid, "project": cwd, "ts": int(time.time() * 1000)}

if ev == "UserPromptSubmit":
    text = (d.get("prompt") or "").strip()
    if not text:
        raise SystemExit(0)
    out.update({"role": "user", "kind": "turn", "text": text})
elif ev == "PostToolUse":
    name = d.get("tool_name") or ""
    inp = d.get("tool_input") or {}
    text = json.dumps(inp, ensure_ascii=False) if isinstance(inp, dict) else str(inp)
    out.update({"role": "tool", "kind": "tool_call", "tool": name, "text": text})
    if isinstance(inp, dict):
        p = inp.get("file_path") or inp.get("path")
        if p:
            out["path"] = p
    resp = d.get("tool_response")
    if resp is not None:
        body = resp if isinstance(resp, str) else json.dumps(resp, ensure_ascii=False)
        # 工具结果单独一条（fix/blame 靠它），与调用分开更贴近 mnemo 的事件模型
        print(json.dumps(out, ensure_ascii=False))
        out.update({"role": "tool", "kind": "tool_result", "text": body[:4000]})
        out.pop("path", None)
else:
    raise SystemExit(0)   # 其它事件不管

print(json.dumps(out, ensure_ascii=False))
PY
)
[ -n "${line// }" ] || exit 0

printf '%s\n' "$line" | timeout 2 "$BIN" ingest --source "$SRC" --harness claude --quiet --db "$DB" >/dev/null 2>&1
exit 0
