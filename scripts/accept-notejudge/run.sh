#!/usr/bin/env bash
# 笔记边「结论相反」判定验收（P2 口径）：30 组笔记对（20 真相反 + 10 互补）→ 真模型 → 打分。
#
# 为什么这样验：contradicts 边的对错全靠模型判，单测只能证明"写进去了"。
#
# 用法：
#   MNEMO_LLM_ENDPOINT=https://api.example.com/v1 \
#   MNEMO_LLM_MODEL=<model-id> \
#   MNEMO_LLM_KEY=... \
#   bash scripts/accept-notejudge/run.sh [目录]
set -euo pipefail
cd "$(dirname "$0")/../.."

DIR=${1:-${DIR:-/tmp/accept-notejudge}}
DB="$DIR/mnemo.db"
: "${MNEMO_LLM_ENDPOINT:?需要 MNEMO_LLM_ENDPOINT（OpenAI 兼容，例 https://api.x.com/v1）}"
: "${MNEMO_LLM_MODEL:?需要 MNEMO_LLM_MODEL（例 gpt-4o-mini / teleai/xing4.1-preview）}"
KEY_ENV=${MNEMO_LLM_KEY_ENV:-MNEMO_LLM_KEY}

BIN="$DIR/mnemo"
rm -rf "$DIR"
mkdir -p "$DIR"
go build -o "$BIN" ./cmd/mnemo

export MNEMO_TIER=pro
export MNEMO_LLM_CONTRAST_MAX=40

echo "== 1/3 造 30 组笔记对（带 related 边）"
go run ./scripts/accept-notejudge -db "$DB" -seed

echo "== 2/3 配通道 + 跑一轮判定"
"$BIN" model on note-contradict --db "$DB" >/dev/null
"$BIN" model set llm_endpoint "$MNEMO_LLM_ENDPOINT" --db "$DB" >/dev/null
"$BIN" model set llm_model "$MNEMO_LLM_MODEL" --db "$DB" >/dev/null
"$BIN" model set llm_key_env "$KEY_ENV" --db "$DB" >/dev/null
"$BIN" model set llm_max_calls 40 --db "$DB" >/dev/null
"$BIN" llm run --only note-contradict --db "$DB" | tail -3

echo "== 3/3 打分"
go run ./scripts/accept-notejudge -db "$DB" -score
