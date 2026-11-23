#!/usr/bin/env bash
# 最通用的接入方式：任何能跑 shell 的 harness / 脚本都能把一段话喂进 mnemo。
#
# 用法（三种都行）：
#   scripts/hooks/generic.sh "用户说了什么"                     # 当一条 user turn
#   echo "用户说了什么" | scripts/hooks/generic.sh               # 从 stdin 读
#   MINEMO_ROLE=assistant scripts/hooks/generic.sh "回答内容"     # 换角色
#
# 环境变量：
#   MNEMO_BIN       mnemo 可执行文件（默认 ~/.local/bin/mnemo）
#   MNEMO_DB        库路径（默认 ~/.mnemo/mnemo.db）
#   MNEMO_SESSION   会话 id（默认「harness名-当天」；同一段对话请传同一个）
#   MNEMO_SOURCE    源 id（默认 generic）
#   MNEMO_ROLE      user | assistant | tool（默认 user）
# 设计取舍：不做任何"聪明"的解析 —— 这里只负责把一段文本变成一行 NDJSON。
# 会话/项目/时间的推断都在 mnemo ingest 里（它有别名与兜底），脚本越薄越不容易坏。
set -euo pipefail

BIN="${MNEMO_BIN:-$HOME/.local/bin/mnemo}"
DB="${MNEMO_DB:-$HOME/.mnemo/mnemo.db}"
SRC="${MNEMO_SOURCE:-generic}"
SID="${MNEMO_SESSION:-}"
ROLE="${MNEMO_ROLE:-user}"

text="${1:-}"
if [ -z "$text" ]; then
  text="$(cat)"
fi
if [ -z "${text// }" ]; then
  exit 0   # 空输入直接跳过：空正文会在 FTS 里制造噪声
fi

# 用 python 生成 JSON（转义、时间戳都由它做；不依赖 jq 是否装了）
line=$(TEXT="$text" ROLE="$ROLE" SID="$SID" PWDIR="$PWD" python3 - <<'PY'
import json, os, time
rec = {
    "role": os.environ["ROLE"],
    "text": os.environ["TEXT"],
    "project": os.environ["PWDIR"],
    "ts": int(time.time() * 1000),
}
if os.environ.get("SID"):
    rec["session_id"] = os.environ["SID"]
print(json.dumps(rec, ensure_ascii=False))
PY
)

args=(ingest --source "$SRC" --quiet)
[ -n "$SID" ] && args+=(--session-id "$SID")
printf '%s\n' "$line" | "$BIN" "${args[@]}" --db "$DB"
